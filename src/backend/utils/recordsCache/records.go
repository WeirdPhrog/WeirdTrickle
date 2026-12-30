package recordsCache

import (
	"bytes"
	"context"
	"maps"
	"net"
	"strings"
	"sync"
	"time"
)

type Address struct {
	Address  net.IP
	Deadline time.Time
}

type Alias struct {
	Alias    string
	Deadline time.Time
}

type Records struct {
	locker sync.RWMutex

	// Раздельные map'ы вместо map[string]interface{}
	addresses map[string][]*Address
	// Addresses that clients got for a name through a CNAME or an HTTPS/SVCB
	// target. They stay with this name until their own deadline, but a name that
	// starts to lead to it later must not inherit them.
	issued  map[string][]*Address
	aliases map[string]*Alias
	// HTTPS/SVCB may advertise several targets for the same owner.
	bindings        map[string]map[string]time.Time
	reverseBindings map[string]map[string]time.Time

	// Обратный индекс: alias → []domains, которые на него ссылаются
	reverseAliases map[string][]string
}

func (r *Records) AddAlias(domainName, alias string, ttl uint32) {
	domainName, alias = strings.ToLower(domainName), strings.ToLower(alias)
	if domainName == alias {
		return
	}

	r.locker.Lock()
	defer r.locker.Unlock()

	deadline := time.Now().Add(time.Duration(ttl) * time.Second)

	// Удаляем старый reverse alias если был
	if oldAlias, ok := r.aliases[domainName]; ok {
		if oldAlias.Alias == alias && time.Now().Before(oldAlias.Deadline) {
			if deadline.After(oldAlias.Deadline) {
				oldAlias.Deadline = deadline
			}
			return
		}
		r.removeReverseAlias(oldAlias.Alias, domainName)
	}

	r.aliases[domainName] = &Alias{
		Alias:    alias,
		Deadline: deadline,
	}

	// Добавляем reverse alias
	r.reverseAliases[alias] = append(r.reverseAliases[alias], domainName)
}

// IssueTargets returns the addresses that name leads to now and all names that
// lead to it, and remembers the addresses for these names. Call it for the owner
// of a CNAME or HTTPS/SVCB record after learning all links of the answer: the
// target may have been cached before.
func (r *Records) IssueTargets(name string) ([]string, []*Address) {
	name = strings.ToLower(name)
	r.locker.Lock()
	defer r.locker.Unlock()
	names, addresses := r.aliasesLocked(name), r.targetsLocked(name)
	for _, owner := range names {
		for _, addr := range addresses {
			remember(r.issued, owner, addr.Address, addr.Deadline)
		}
	}
	return names, addresses
}

func (r *Records) removeReverseAlias(alias, domainName string) {
	domains := r.reverseAliases[alias]
	for i, d := range domains {
		if d == domainName {
			// Удаляем элемент без сохранения порядка
			domains[i] = domains[len(domains)-1]
			r.reverseAliases[alias] = domains[:len(domains)-1]
			break
		}
	}
	if len(r.reverseAliases[alias]) == 0 {
		delete(r.reverseAliases, alias)
	}
}

// DetachAlias removes a superseded CNAME without shortening existing IP lifetimes.
func (r *Records) DetachAlias(name string) {
	r.locker.Lock()
	defer r.locker.Unlock()
	r.detachAliasLocked(strings.ToLower(name))
}

// Links are the CNAME and the HTTPS/SVCB targets of a name.
type Links struct {
	alias    Alias
	bindings map[string]time.Time
}

func (r *Records) Links(name string) Links {
	name = strings.ToLower(name)
	r.locker.RLock()
	defer r.locker.RUnlock()
	links := Links{bindings: maps.Clone(r.bindings[name])}
	if alias := r.aliases[name]; alias != nil {
		links.alias = *alias
	}
	return links
}

// SetLinks replaces all links of a name. Like DetachAlias, it leaves the addresses
// that clients have got.
func (r *Records) SetLinks(name string, links Links) {
	name = strings.ToLower(name)
	r.locker.Lock()
	defer r.locker.Unlock()
	r.detachAliasLocked(name)
	if links.alias.Alias != "" {
		r.aliases[name] = &links.alias
		r.reverseAliases[links.alias.Alias] = append(r.reverseAliases[links.alias.Alias], name)
	}
	for target := range r.bindings[name] {
		r.removeBindingLocked(name, target)
	}
	for target, deadline := range links.bindings {
		r.addBindingLocked(name, target, deadline)
	}
}

func (r *Records) removeBindingLocked(owner, target string) {
	delete(r.bindings[owner], target)
	if len(r.bindings[owner]) == 0 {
		delete(r.bindings, owner)
	}
	delete(r.reverseBindings[target], owner)
	if len(r.reverseBindings[target]) == 0 {
		delete(r.reverseBindings, target)
	}
}

func (r *Records) detachAliasLocked(name string) {
	if a := r.aliases[name]; a != nil {
		r.removeReverseAlias(a.Alias, name)
		delete(r.aliases, name)
	}
}

// AddAddress returns when the address expires if there is no other answer.
func (r *Records) AddAddress(domainName string, addr net.IP, ttl uint32) time.Time {
	return r.recordAddress(domainName, addr, ttl, true)
}

// A service hint can coexist with a CNAME. Only a direct A/AAAA replaces it.
func (r *Records) AddHint(domainName string, addr net.IP, ttl uint32) time.Time {
	return r.recordAddress(domainName, addr, ttl, false)
}

func (r *Records) recordAddress(name string, addr net.IP, ttl uint32, direct bool) time.Time {
	name = strings.ToLower(name)
	r.locker.Lock()
	defer r.locker.Unlock()

	if direct {
		r.detachAliasLocked(name)
	}
	deadline := time.Now().Add(time.Duration(ttl) * time.Second)
	remember(r.addresses, name, addr, deadline)
	if len(r.reverseAliases[name]) == 0 && len(r.reverseBindings[name]) == 0 {
		return deadline
	}
	// Once a CNAME or an HTTPS/SVCB target expires or changes, it must neither
	// add new IPs nor extend old ones, but the client still uses those it has got.
	for _, owner := range r.aliasesLocked(name)[1:] {
		remember(r.issued, owner, addr, deadline)
	}
	return deadline
}

func remember(all map[string][]*Address, domainName string, addr net.IP, deadline time.Time) {
	addresses := all[domainName]
	for _, aRecord := range addresses {
		// Compare bytes, not net.IP.Equal: a 4-byte A address and a 16-byte
		// IPv4-mapped AAAA address are routed through different ipsets.
		//lint:ignore SA1021 the byte form is what selects the ipset
		if bytes.Equal(aRecord.Address, addr) {
			// Another client may still use an earlier answer with a longer TTL.
			if deadline.After(aRecord.Deadline) {
				aRecord.Deadline = deadline
			}
			return
		}
	}

	all[domainName] = append(addresses, &Address{
		Address:  bytes.Clone(addr),
		Deadline: deadline,
	})
}

func (r *Records) AddBinding(owner, target string, ttl uint32) {
	owner, target = strings.ToLower(owner), strings.ToLower(target)
	if owner == target || target == "" || target == "." {
		return
	}
	r.locker.Lock()
	defer r.locker.Unlock()
	r.addBindingLocked(owner, target, time.Now().Add(time.Duration(ttl)*time.Second))
}

func (r *Records) addBindingLocked(owner, target string, deadline time.Time) {
	if r.bindings[owner] == nil {
		r.bindings[owner] = make(map[string]time.Time)
	}
	if deadline.After(r.bindings[owner][target]) {
		r.bindings[owner][target] = deadline
		if r.reverseBindings[target] == nil {
			r.reverseBindings[target] = make(map[string]time.Time)
		}
		r.reverseBindings[target][owner] = deadline
	}
}

// GetAliases возвращает все домены, которые ссылаются на данный (прямо или транзитивно)
func (r *Records) GetAliases(domainName string) []string {
	domainName = strings.ToLower(domainName)
	r.locker.RLock()
	defer r.locker.RUnlock()

	return r.aliasesLocked(domainName)
}

func (r *Records) aliasesLocked(domainName string) []string {
	result := []string{domainName}
	seen := make(map[string]struct{})
	seen[domainName] = struct{}{}
	now := time.Now()

	for i := 0; i < len(result); i++ {
		current := result[i]

		for _, pointing := range r.reverseAliases[current] {
			if alias := r.aliases[pointing]; alias == nil || !now.Before(alias.Deadline) {
				continue
			}
			if _, ok := seen[pointing]; ok {
				continue
			}
			seen[pointing] = struct{}{}
			result = append(result, pointing)
		}
		for owner, deadline := range r.reverseBindings[current] {
			if !now.Before(deadline) {
				continue
			}
			if _, ok := seen[owner]; !ok {
				seen[owner] = struct{}{}
				result = append(result, owner)
			}
		}
	}

	return result
}

// GetAddresses returns every address that clients may still use for the name.
// It must not follow the links: a group can be rebuilt while an answer is being
// learned, when a new link still leads to a former target.
func (r *Records) GetAddresses(domainName string) []*Address {
	domainName = strings.ToLower(domainName)
	r.locker.RLock()
	defer r.locker.RUnlock()
	return liveAddresses(r.addresses[domainName], r.issued[domainName])
}

// targetsLocked returns the addresses that the name leads to now.
func (r *Records) targetsLocked(domainName string) []*Address {
	now := time.Now()
	seen := make(map[string]struct{})
	seen[domainName] = struct{}{}

	queue := []string{domainName}
	var found [][]*Address
	for len(queue) > 0 {
		domainName, queue = queue[0], queue[1:]
		for target, deadline := range r.bindings[domainName] {
			if _, ok := seen[target]; !ok && now.Before(deadline) {
				seen[target] = struct{}{}
				queue = append(queue, target)
			}
		}
		// An owner can still have live A/AAAA or HTTPS hints when it
		// switches to a CNAME. Walk both paths, including chained aliases.
		found = append(found, r.addresses[domainName])

		alias, ok := r.aliases[domainName]
		if !ok || !now.Before(alias.Deadline) {
			continue
		}

		// Защита от циклов
		if _, ok := seen[alias.Alias]; ok {
			continue
		}
		seen[alias.Alias] = struct{}{}
		queue = append(queue, alias.Alias)
	}
	return liveAddresses(found...)
}

// liveAddresses copies the unexpired addresses, each IP once with its longest
// lifetime.
func liveAddresses(lists ...[]*Address) []*Address {
	now := time.Now()
	var result []*Address
	byIP := make(map[string]*Address)
	for _, addresses := range lists {
		for _, addr := range addresses {
			if !now.Before(addr.Deadline) {
				continue
			}
			if prior := byIP[string(addr.Address)]; prior != nil {
				if addr.Deadline.After(prior.Deadline) {
					prior.Deadline = addr.Deadline
				}
				continue
			}
			copy := &Address{Address: bytes.Clone(addr.Address), Deadline: addr.Deadline}
			byIP[string(addr.Address)] = copy
			result = append(result, copy)
		}
	}
	return result
}

// ListKnownDomains returns the names that have addresses.
func (r *Records) ListKnownDomains() []string {
	r.locker.RLock()
	defer r.locker.RUnlock()

	// Собираем уникальные домены из обоих map'ов
	domains := make(map[string]struct{}, len(r.addresses)+len(r.issued))

	for name := range r.addresses {
		domains[name] = struct{}{}
	}
	for name := range r.issued {
		domains[name] = struct{}{}
	}

	result := make([]string, 0, len(domains))
	for name := range domains {
		result = append(result, name)
	}
	return result
}

// cleanupRecords удаляет истёкшие записи
func (r *Records) cleanupRecords() {
	r.locker.Lock()
	defer r.locker.Unlock()

	now := time.Now()

	// Очистка адресов
	for _, all := range []map[string][]*Address{r.addresses, r.issued} {
		for name, addresses := range all {
			idx := 0
			for _, addr := range addresses {
				if now.Before(addr.Deadline) {
					addresses[idx] = addr
					idx++
				}
			}
			if idx == 0 {
				delete(all, name)
			} else {
				clear(addresses[idx:])
				all[name] = addresses[:idx]
			}
		}
	}

	// Очистка алиасов
	for name, alias := range r.aliases {
		if !now.Before(alias.Deadline) {
			r.removeReverseAlias(alias.Alias, name)
			delete(r.aliases, name)
		}
	}
	for owner, targets := range r.bindings {
		for target, deadline := range targets {
			if !now.Before(deadline) {
				r.removeBindingLocked(owner, target)
			}
		}
	}
}

// StartCleanup запускает фоновую очистку с заданным интервалом
func (r *Records) StartCleanup(ctx context.Context, interval time.Duration) {
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				r.cleanupRecords()
			case <-ctx.Done():
				return
			}
		}
	}()
}

func New() *Records {
	return &Records{
		addresses:       make(map[string][]*Address),
		issued:          make(map[string][]*Address),
		aliases:         make(map[string]*Alias),
		bindings:        make(map[string]map[string]time.Time),
		reverseBindings: make(map[string]map[string]time.Time),
		reverseAliases:  make(map[string][]string),
	}
}
