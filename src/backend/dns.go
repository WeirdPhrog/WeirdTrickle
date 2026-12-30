package magitrickle

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"

	"github.com/miekg/dns"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

var hexDigits = []byte("0123456789abcdef")

// ipset's maximum finite timeout, in seconds (see ipset's timeout option).
const maxRoutingTTL = 2147483

// answerReserve is the time that a client has at least to receive an answer and to
// use its addresses.
const answerReserve = 500 * time.Millisecond

func routingTTL(ttl uint32, additional time.Duration) uint32 {
	seconds := uint64(ttl)
	if additional > 0 {
		seconds += uint64(additional / time.Second)
		if additional%time.Second != 0 {
			seconds++
		}
	}
	if seconds == 0 {
		// DNS TTL=0 must not become an ipset entry with a permanent lifetime.
		return 1
	}
	if seconds > maxRoutingTTL {
		return maxRoutingTTL
	}
	return uint32(seconds)
}

// limitTTLs makes sure that a client does not use an answer longer than its routes
// exist: they count from the arrival of the answer, but the client starts now, and
// an edit may have delayed the answer. It returns nil if the answer may stay as it is.
func limitTTLs(msg dns.Msg, additional, elapsed time.Duration) (*dns.Msg, error) {
	// Most answers stay as they are, so copy a section only for its first change.
	sections, changed := [...][]dns.RR{msg.Answer, msg.Ns, msg.Extra}, false
	for n, records := range sections {
		copied := false
		for i, rr := range records {
			if rr == nil || rr.Header().Rrtype == dns.TypeOPT {
				continue // The TTL of OPT holds flags.
			}
			ttl := rr.Header().Ttl
			left := time.Duration(routingTTL(ttl, additional))*time.Second - elapsed - answerReserve
			if left < 0 {
				switch rr.Header().Rrtype {
				case dns.TypeA, dns.TypeAAAA, dns.TypeCNAME, dns.TypeHTTPS, dns.TypeSVCB:
					return nil, fmt.Errorf("the answer for %s has expired while it waited for routing", trimFQDN(rr.Header().Name))
				}
			}
			limit := uint32(max(left, 0) / time.Second)
			if limit >= ttl {
				continue
			}
			if !copied {
				sections[n] = slices.Clone(records)
				copied, changed = true, true
			}
			rr = dns.Copy(rr)
			rr.Header().Ttl = limit
			sections[n][i] = rr
		}
	}
	if !changed {
		return nil, nil
	}
	limited := msg
	limited.Answer, limited.Ns, limited.Extra = sections[0], sections[1], sections[2]
	return &limited, nil
}

func formatID(id uint16) string {
	return string([]byte{
		hexDigits[id>>12&0xf],
		hexDigits[id>>8&0xf],
		hexDigits[id>>4&0xf],
		hexDigits[id&0xf],
	})
}

func trimFQDN(name string) string {
	if len(name) > 0 && name[len(name)-1] == '.' {
		return name[:len(name)-1]
	}
	return name
}

func (a *App) startDNSListeners(ctx context.Context) error {
	host := a.Config().DNSProxy.Host.HostPort()
	udp, err := net.ResolveUDPAddr("udp", host)
	if err != nil {
		return fmt.Errorf("failed to resolve udp address: %w", err)
	}
	tcp, err := net.ResolveTCPAddr("tcp", host)
	if err != nil {
		return fmt.Errorf("failed to resolve tcp address: %w", err)
	}
	if err := a.dnsMITM.ListenUDP(ctx, udp); err != nil {
		return err
	}
	return a.dnsMITM.ListenTCP(ctx, tcp)
}

// dnsRequestHook обрабатывает входящие DNS-запросы
func (a *App) dnsRequestHook(clientAddr net.Addr, reqMsg dns.Msg, network string) (*dns.Msg, *dns.Msg, error) {
	if zerolog.GlobalLevel() <= zerolog.DebugLevel {
		var clientAddrStr string
		if clientAddr != nil {
			clientAddrStr = clientAddr.String()
		}
		idStr := formatID(reqMsg.Id)

		log.Debug().
			Str("id", idStr).
			Str("clientAddr", clientAddrStr).
			Str("network", network).
			Msg("request received")

		for _, q := range reqMsg.Question {
			log.Debug().
				Str("id", idStr).
				Str("name", q.Name).
				Int("qtype", int(q.Qtype)).
				Int("qclass", int(q.Qclass)).
				Str("clientAddr", clientAddrStr).
				Str("network", network).
				Msg("requested record")
		}
	}
	if a.Config().DNSProxy.DisableFakePTR {
		return nil, nil, nil
	}

	if len(reqMsg.Question) == 1 && reqMsg.Question[0].Qtype == dns.TypePTR {
		respMsg := &dns.Msg{
			MsgHdr: dns.MsgHdr{
				Id:                 reqMsg.Id,
				Response:           true,
				RecursionAvailable: true,
				Rcode:              dns.RcodeNameError,
			},
			Question: reqMsg.Question,
		}
		return nil, respMsg, nil
	}

	return nil, nil, nil
}

// dnsResponseHook installs routing before returning usable addresses to a client.
// Only what the client receives is routed: a dropped address must not reach an
// ipset, let alone fail the whole answer.
func (a *App) dnsResponseHook(clientAddr net.Addr, reqMsg dns.Msg, respMsg dns.Msg, network string) (*dns.Msg, error) {
	a.forgetLinks(respMsg)
	var filtered *dns.Msg
	if !a.Config().DNSProxy.DisableDropAAAA {
		// HTTPS/SVCB ipv6hint can otherwise bypass AAAA filtering entirely.
		var answersChanged, nsChanged, extraChanged bool
		respMsg.Answer, answersChanged = withoutIPv6(respMsg.Answer)
		respMsg.Ns, nsChanged = withoutIPv6(respMsg.Ns)
		respMsg.Extra, extraChanged = withoutIPv6(respMsg.Extra)
		if answersChanged || nsChanged || extraChanged {
			respMsg.AuthenticatedData = false
			filtered = &respMsg
		}
	}
	limited, err := a.handleMessage(respMsg, clientAddr, network)
	if err != nil {
		log.Error().Err(err).Msg("DNS routing failed; withholding addresses")
		failure := new(dns.Msg)
		failure.SetRcode(&reqMsg, dns.RcodeServerFailure)
		return failure, nil
	}
	if limited != nil {
		return limited, nil
	}
	return filtered, nil
}

// forgetLinks removes the links of names that have none any more according to an
// answer that brings nothing to route: AAAA records are filtered, and other names
// have no records at all. Otherwise the next address of a former target would get
// into the groups of the name. Addresses that clients have got stay. An answer that
// is truncated or reports a failure tells nothing, whatever it contains.
func (a *App) forgetLinks(msg dns.Msg) {
	if msg.Truncated {
		return
	}
	a.dnsAnswerMu.Lock()
	defer a.dnsAnswerMu.Unlock()
	switch msg.Rcode {
	case dns.RcodeSuccess:
		for _, records := range [...][]dns.RR{msg.Answer, msg.Extra} {
			for _, rr := range records {
				if aaaa, ok := rr.(*dns.AAAA); ok {
					a.recordsCache.DetachAlias(trimFQDN(aaaa.Hdr.Name))
				}
			}
		}
		// Other types tell nothing: filters leave AAAA and HTTPS without an answer
		// even if the name has a CNAME.
		if len(msg.Answer) == 0 && len(msg.Question) == 1 && msg.Question[0].Qtype == dns.TypeA {
			a.recordsCache.DetachAlias(trimFQDN(msg.Question[0].Name))
		}
	case dns.RcodeNameError:
		// What does not exist is the last target.
		var names []string
		for _, question := range msg.Question {
			names = append(names, trimFQDN(question.Name))
		}
		linked, additional := make(map[string]bool), a.Config().Netfilter.IPSet.AdditionalTTL
		for _, rr := range msg.Answer {
			if cname, ok := rr.(*dns.CNAME); ok {
				owner, target := trimFQDN(cname.Hdr.Name), trimFQDN(cname.Target)
				a.recordsCache.AddAlias(owner, target, routingTTL(cname.Hdr.Ttl, additional))
				names, linked[strings.ToLower(owner)] = append(names, target), true
			}
		}
		for _, name := range names {
			if !linked[strings.ToLower(name)] {
				a.recordsCache.SetLinks(name, recordsCache.Links{})
			}
		}
	}
}

func withoutIPv6(records []dns.RR) ([]dns.RR, bool) {
	result := make([]dns.RR, 0, len(records))
	changed := false
	for _, rr := range records {
		if rr == nil || rr.Header().Rrtype == dns.TypeAAAA {
			changed = true
			continue
		}
		binding := serviceBinding(rr)
		hasIPv6 := false
		if binding != nil {
			for _, value := range binding.Value {
				if value.Key() == dns.SVCB_IPV6HINT {
					hasIPv6 = true
				}
			}
		}
		if !hasIPv6 {
			result = append(result, rr)
			continue
		}
		changed = true
		switch v := rr.(type) {
		case *dns.HTTPS:
			rr = dns.Copy(v)
			binding = &rr.(*dns.HTTPS).SVCB
		case *dns.SVCB:
			rr = dns.Copy(v)
			binding = rr.(*dns.SVCB)
		}
		if binding != nil {
			values := binding.Value[:0]
			valid := true
			for _, value := range binding.Value {
				if mandatory, ok := value.(*dns.SVCBMandatory); ok {
					for _, key := range mandatory.Code {
						if key == dns.SVCB_IPV6HINT {
							valid = false
						}
					}
				}
				if value.Key() != dns.SVCB_IPV6HINT {
					values = append(values, value)
				}
			}
			if !valid {
				continue
			}
			binding.Value = values
		}
		result = append(result, rr)
	}
	return result, changed
}

func serviceBinding(rr dns.RR) *dns.SVCB {
	switch v := rr.(type) {
	case *dns.HTTPS:
		return &v.SVCB
	case *dns.SVCB:
		return v
	}
	return nil
}

// handleMessage routes the addresses of an answer. It returns another answer if the
// client must not keep the records as long as this one says.
func (a *App) handleMessage(msg dns.Msg, clientAddr net.Addr, network string) (*dns.Msg, error) {
	if msg.Rcode != dns.RcodeSuccess {
		return nil, nil
	}
	var idStr, client string
	if zerolog.GlobalLevel() <= zerolog.DebugLevel {
		idStr = formatID(msg.Id)
		if clientAddr != nil {
			client = clientAddr.String()
		}
	}
	received, additional := time.Now(), a.Config().Netfilter.IPSet.AdditionalTTL
	record := a.recordAnswer
	if msg.Truncated {
		record = a.recordTruncated
	}
	routes, err := record(slices.Concat(msg.Answer, msg.Extra), additional)
	for _, route := range routes {
		if event := log.Debug(); event.Enabled() {
			event.Str("id", idStr).Str("name", route.names[0]).Str("address", route.ip.String()).
				Str("clientAddr", client).Str("network", network).Msg("processing DNS address")
		}
	}
	if err := errors.Join(err, a.routeAnswer(routes)); err != nil {
		return nil, err
	}
	// Do not record the answer again instead: a newer one may have replaced its
	// CNAME meanwhile.
	return limitTTLs(msg, additional, time.Since(received))
}

// dnsRoute is an address with all names that lead to it, its own name first.
type dnsRoute struct {
	names []string
	ip    net.IP
	until time.Time
}

// recordAnswer remembers an answer and returns the addresses to route.
//
// Simultaneous answers can give one name different CNAMEs, and the cache keeps
// only the latest. An answer is therefore recorded as a whole: if another one
// replaced the CNAME halfway, the client would get an address that no longer
// leads to the routed name and has no route. Routing can wait for an update of
// the rules, so it must stay outside the lock.
func (a *App) recordAnswer(records []dns.RR, additional time.Duration) ([]dnsRoute, error) {
	a.dnsAnswerMu.Lock()
	defer a.dnsAnswerMu.Unlock()
	return a.recordAnswerLocked(records, additional)
}

// recordTruncated does the same for an answer that a client should ignore and ask
// for again over TCP (RFC 2181). Some use its addresses nevertheless, so they get
// the same routes, but the names keep the links that they had before. Nothing reads
// the links without the lock.
func (a *App) recordTruncated(records []dns.RR, additional time.Duration) ([]dnsRoute, error) {
	a.dnsAnswerMu.Lock()
	defer a.dnsAnswerMu.Unlock()
	former := make(map[string]recordsCache.Links)
	for _, rr := range records {
		name := trimFQDN(rr.Header().Name)
		former[name] = a.recordsCache.Links(name)
	}
	defer func() {
		for name, links := range former {
			a.recordsCache.SetLinks(name, links)
		}
	}()
	return a.recordAnswerLocked(records, additional)
}

func (a *App) recordAnswerLocked(records []dns.RR, additional time.Duration) ([]dnsRoute, error) {
	// Learn the whole alias graph before any addresses, regardless of RR order.
	for _, rr := range records {
		switch v := rr.(type) {
		case *dns.A, *dns.AAAA:
			// A former target may appear before the owner's direct answer.
			if len(records) > 1 {
				a.recordsCache.DetachAlias(trimFQDN(rr.Header().Name))
			}
		case *dns.CNAME:
			a.recordsCache.AddAlias(trimFQDN(v.Hdr.Name), trimFQDN(v.Target), routingTTL(v.Hdr.Ttl, additional))
		default:
			if binding := serviceBinding(rr); binding != nil {
				a.recordsCache.AddBinding(trimFQDN(binding.Hdr.Name), trimFQDN(binding.Target), routingTTL(binding.Hdr.Ttl, additional))
			}
		}
	}
	var routes []dnsRoute
	var errs []error
	add := func(header dns.RR_Header, ip net.IP, size int) {
		name := trimFQDN(header.Name)
		if len(ip) != size {
			errs = append(errs, fmt.Errorf("invalid address for %s", name))
			return
		}
		hint := header.Rrtype == dns.TypeHTTPS || header.Rrtype == dns.TypeSVCB
		// Upstream blocklists answer with these. They have no route, and sets that
		// share them would have to wait for each other.
		if ip.IsUnspecified() || ip.IsLoopback() {
			if !hint {
				a.recordsCache.DetachAlias(name) // The same as AddAddress does.
			}
			return
		}
		record := a.recordsCache.AddAddress
		if hint {
			record = a.recordsCache.AddHint
		}
		until := record(name, ip, routingTTL(header.Ttl, additional))
		routes = append(routes, dnsRoute{a.recordsCache.GetAliases(name), ip, until})
	}
	addTargets := func(name string) {
		names, addresses := a.recordsCache.IssueTargets(name)
		for _, address := range addresses {
			routes = append(routes, dnsRoute{names, address.Address, address.Deadline})
		}
	}
	for _, rr := range records {
		switch v := rr.(type) {
		case *dns.A:
			add(v.Hdr, v.A.To4(), net.IPv4len)
		case *dns.AAAA:
			add(v.Hdr, v.AAAA, net.IPv6len)
		case *dns.CNAME:
			addTargets(trimFQDN(v.Hdr.Name))
		default:
			if binding := serviceBinding(rr); binding != nil {
				for _, value := range binding.Value {
					switch hints := value.(type) {
					case *dns.SVCBIPv4Hint:
						for _, ip := range hints.Hint {
							add(binding.Hdr, ip.To4(), net.IPv4len)
						}
					case *dns.SVCBIPv6Hint:
						for _, ip := range hints.Hint {
							add(binding.Hdr, ip.To16(), net.IPv6len)
						}
					}
				}
				addTargets(trimFQDN(binding.Hdr.Name))
			}
		}
	}
	return routes, errors.Join(errs...)
}

// errExclusive tells that an answer needs the exclusive lock, because other sets
// have to be held before the client gets it.
var errExclusive = errors.New("exclusive lock needed")

// routeAnswer installs the routes of an answer. No edit may run meanwhile: the
// former set of an address could already have given it up before the next one has
// it. Only answers that no old or new rule concerns do not wait for an edit.
func (a *App) routeAnswer(routes []dnsRoute) error {
	if len(routes) == 0 {
		return nil
	}
	if !a.stateMu.TryRLock() {
		if !a.concernsRouting(routes) {
			return nil
		}
		a.stateMu.RLock()
	}
	err := a.routeAnswerLocked(routes, false)
	a.stateMu.RUnlock()
	if errors.Is(err, errExclusive) {
		a.stateMu.Lock()
		defer a.stateMu.Unlock()
		return a.routeAnswerLocked(routes, true) // Everything again: an edit may have run.
	}
	return err
}

func (a *App) routeAnswerLocked(routes []dnsRoute, exclusive bool) error {
	var errs []error
	for _, route := range routes {
		err := a.routeAddress(route, exclusive)
		if errors.Is(err, errExclusive) {
			return err
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (a *App) routeAddress(route dnsRoute, exclusive bool) error {
	addr, ok := netip.AddrFromSlice(route.ip)
	if !ok {
		return fmt.Errorf("invalid address %s", route.ip)
	}
	groups := a.ruleSetSnapshotLocked()
	for _, group := range groups {
		group.learn(route.names, addr, route.until)
	}
	rejected := a.checkRouting(addr)
	var errs []error
	for _, group := range groups {
		matched, err := group.addDNSAddress(route.names, addr, route.until, rejected != nil)
		if err != nil {
			errs = append(errs, fmt.Errorf("group %s: %w", group.IDValue(), err))
			rejected = a.checkRouting(addr) // A blackhole may have started to wait.
		} else if matched && zerolog.GlobalLevel() <= zerolog.DebugLevel {
			log.Debug().Str("address", addr.String()).Str("group", group.DisplayName()).
				Str("groupId", group.IDValue().String()).Msg("added to routing")
		}
	}
	if rejected == nil {
		rejected = a.checkRouting(addr)
	}
	if rejected != nil {
		// A blackhole may lack the address since a moment ago, or lose it too early.
		// If another answer has brought it, that did not find it in the sets above.
		for _, group := range groups {
			if group.lacks(addr) && !a.holdBehindAddress(group, addr, exclusive) {
				return errExclusive
			}
		}
	}
	return errors.Join(append(errs, rejected)...)
}

// learn takes note of an address for the domains of a set that waits for
// recovery.
func (g *RuleSet) learn(names []string, addr netip.Addr, until time.Time) {
	if g.restoreState.Load() == nil {
		return
	}
	g.locker.Lock()
	defer g.locker.Unlock()
	if state := g.restoreState.Load(); state != nil && g.model.Load().domains.Matches(names) {
		g.expect(state, addr, until)
	}
}

// expect notes that a set that waits for recovery should have an address until some
// time. If the kernel refuses that, the next attempt to restore the set must not
// take it for complete. Caller holds g.locker.
func (g *RuleSet) expect(state *routingRestoreState, addr netip.Addr, until time.Time) {
	prefix := netip.PrefixFrom(addr, addr.BitLen())
	wanted := g.wanted(state)
	wanted.add(prefix, until)
	if g.ipset == nil {
		return
	}
	if found, err := g.ipset.Contains(addr); !found || err != nil || g.ipset.Add(prefix, wanted.until[prefix]) != nil {
		g.lacking = true
	}
}

// lacks reports whether a set that waits for recovery does not route an address
// for as long as its rules ask for: an entry that the kernel did not extend expires
// before the next attempt to restore the set.
func (g *RuleSet) lacks(addr netip.Addr) bool {
	g.locker.Lock()
	defer g.locker.Unlock()
	state := g.restoreState.Load()
	if state == nil || !g.ConfiguredEnabled() {
		return false
	}
	until, wanted := g.wanted(state).find(addr)
	return wanted && (!g.linked() || g.app.routingOrderPending.Load() || !g.ipset.Keeps(addr, until))
}

// Match and add under one lock: a concurrent group edit must not add a DNS
// address using a previous model's rules after the new model was published.
// If DNS rejects the address because another set lacks it, a VPN set does not get
// it, but keeps it as long as after any other answer. A blackhole that cannot get
// the address waits for recovery at once: no other set may route it until then.
func (g *RuleSet) addDNSAddress(names []string, addr netip.Addr, until time.Time, rejected bool) (bool, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	// A set that could not be restored may be stopped, but still owns its domains.
	if !g.ConfiguredEnabled() || !g.Enabled() && g.restoreState.Load() == nil {
		return false, nil
	}
	if !g.model.Load().domains.Matches(names) {
		return false, nil
	}
	// Until a failed edit is undone, the firewall may lack some of the rules,
	// even if the set is linked.
	if state := g.restoreState.Load(); state != nil {
		g.expect(state, addr, until)
		return true, fmt.Errorf("routing is not ready")
	}
	err := errors.New("routing is not ready")
	if g.linked() {
		if rejected && g.RouteInterface() != netfilterTools.Blackhole {
			if found, err := g.ipset.Contains(addr); !found || err != nil {
				g.lacking = true
				return true, err
			}
		}
		err = g.ipset.Add(netip.PrefixFrom(addr, addr.BitLen()), until)
	}
	if err != nil {
		g.lacking = true
		if g.RouteInterface() == netfilterTools.Blackhole {
			// From now on no answer may return the address, whatever its name is.
			g.recordRestoreFailure(err, time.Now())
			g.wanted(g.restoreState.Load()).add(netip.PrefixFrom(addr, addr.BitLen()), until)
		}
	}
	return true, err
}
