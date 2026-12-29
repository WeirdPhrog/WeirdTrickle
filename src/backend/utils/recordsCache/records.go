package recordsCache

import (
	"bytes"
	"context"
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
	aliases   map[string]*Alias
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
	if ttl > 0 {
		r.rememberTargetLocked(domainName, alias)
	}
}

// The target may have been cached before the record that leads to it.
func (r *Records) rememberTargetLocked(owner, target string) {
	for _, addr := range r.addressesLocked(target) {
		r.rememberAddressLocked(owner, addr.Address, addr.Deadline)
	}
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

func (r *Records) detachAliasLocked(name string) {
	if a := r.aliases[name]; a != nil {
		r.removeReverseAlias(a.Alias, name)
		delete(r.aliases, name)
	}
}

func (r *Records) AddAddress(domainName string, addr net.IP, ttl uint32) {
	r.recordAddress(domainName, addr, ttl, true)
}

// A service hint can coexist with a CNAME. Only a direct A/AAAA replaces it.
func (r *Records) AddHint(domainName string, addr net.IP, ttl uint32) {
	r.recordAddress(domainName, addr, ttl, false)
}

func (r *Records) recordAddress(name string, addr net.IP, ttl uint32, direct bool) {
	name = strings.ToLower(name)
	r.locker.Lock()
	defer r.locker.Unlock()

	if direct {
		r.detachAliasLocked(name)
	}
	r.rememberAddressLocked(name, addr, time.Now().Add(time.Duration(ttl)*time.Second))
}

// Retain each issued IP with its own deadline for every name that leads to it
// now. Once a CNAME or an HTTPS/SVCB target expires or changes, it must neither
// add new IPs nor extend old ones, but the client still uses those it has got.
func (r *Records) rememberAddressLocked(name string, addr net.IP, deadline time.Time) {
	r.addAddressLocked(name, addr, deadline)
	if len(r.reverseAliases[name]) == 0 && len(r.reverseBindings[name]) == 0 {
		return
	}
	for _, owner := range r.aliasesLocked(name)[1:] {
		r.addAddressLocked(owner, addr, deadline)
	}
}

func (r *Records) addAddressLocked(domainName string, addr net.IP, deadline time.Time) {
	addresses := r.addresses[domainName]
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

	r.addresses[domainName] = append(addresses, &Address{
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
	if r.bindings[owner] == nil {
		r.bindings[owner] = make(map[string]time.Time)
	}
	now := time.Now()
	deadline := now.Add(time.Duration(ttl) * time.Second)
	if previous := r.bindings[owner][target]; deadline.After(previous) {
		r.bindings[owner][target] = deadline
		if r.reverseBindings[target] == nil {
			r.reverseBindings[target] = make(map[string]time.Time)
		}
		r.reverseBindings[target][owner] = deadline
		// While the binding was alive, the owner has got every address anyway.
		if ttl > 0 && !now.Before(previous) {
			r.rememberTargetLocked(owner, target)
		}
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

func (r *Records) GetAddresses(domainName string) []*Address {
	domainName = strings.ToLower(domainName)
	r.locker.RLock()
	defer r.locker.RUnlock()
	return r.addressesLocked(domainName)
}

func (r *Records) addressesLocked(domainName string) []*Address {
	now := time.Now()
	seen := make(map[string]struct{})
	seen[domainName] = struct{}{}

	queue := []string{domainName}
	var result []*Address
	byIP := make(map[string]*Address)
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
		for _, addr := range r.addresses[domainName] {
			if now.Before(addr.Deadline) {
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
	return result
}

func (r *Records) ListKnownDomains() []string {
	r.locker.RLock()
	defer r.locker.RUnlock()

	// Собираем уникальные домены из обоих map'ов
	domains := make(map[string]struct{}, len(r.addresses)+len(r.aliases))

	for name := range r.addresses {
		domains[name] = struct{}{}
	}

	for name := range r.aliases {
		domains[name] = struct{}{}
	}
	for name := range r.bindings {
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
	for name, addresses := range r.addresses {
		idx := 0
		for _, addr := range addresses {
			if now.Before(addr.Deadline) {
				addresses[idx] = addr
				idx++
			}
		}
		if idx == 0 {
			delete(r.addresses, name)
		} else {
			clear(addresses[idx:])
			r.addresses[name] = addresses[:idx]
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
				delete(targets, target)
				delete(r.reverseBindings[target], owner)
				if len(r.reverseBindings[target]) == 0 {
					delete(r.reverseBindings, target)
				}
			}
		}
		if len(targets) == 0 {
			delete(r.bindings, owner)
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
		aliases:         make(map[string]*Alias),
		bindings:        make(map[string]map[string]time.Time),
		reverseBindings: make(map[string]map[string]time.Time),
		reverseAliases:  make(map[string][]string),
	}
}
