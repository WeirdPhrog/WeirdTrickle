package magitrickle

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"

	"magitrickle/utils/netfilterTools"

	"github.com/rs/zerolog/log"
)

// routingGap is a set that waits for recovery and the addresses that it should
// route, but does not. They go where the other sets send them: without any, to
// WAN. The sets that hold them must neither lose nor release them until the gap
// is closed.
type routingGap struct {
	set     *RuleSet
	missing addresses
}

// addresses tells until when each prefix stays. The time is zero for good.
type addresses map[netip.Prefix]time.Time

// has reports whether there is an entry for this very prefix until the given time.
func (a addresses) has(p netip.Prefix, until time.Time) bool {
	own, found := a[p]
	return found && (own.IsZero() || !until.IsZero() && !own.Before(until))
}

// equal reports whether both have the very same entries.
func (a addresses) equal(b addresses) bool {
	return maps.EqualFunc(a, b, time.Time.Equal)
}

// keeper returns a function that reports whether all addresses of a prefix stay
// until the given time, whichever entries have them: a wider one, such as a subnet
// with the address of a domain, or several narrower ones.
func (a addresses) keeper() func(netip.Prefix, time.Time) bool {
	var lengths []int
	longest := 0
	for p := range a {
		if !slices.Contains(lengths, p.Bits()) {
			lengths = append(lengths, p.Bits())
			longest = max(longest, p.Bits())
		}
	}
	var inParts func(netip.Prefix, time.Time) bool
	inParts = func(p netip.Prefix, until time.Time) bool {
		if p.Bits() >= min(longest, p.Addr().BitLen()) {
			return false
		}
		lower, upper := halves(p)
		return (a.has(lower, until) || inParts(lower, until)) && (a.has(upper, until) || inParts(upper, until))
	}
	return func(p netip.Prefix, until time.Time) bool {
		return a.has(p, until) || slices.ContainsFunc(lengths, func(bits int) bool {
			wider, err := p.Addr().Prefix(bits)
			return bits < p.Bits() && err == nil && a.has(wider, until)
		}) || inParts(p, until)
	}
}

// halves splits a prefix that is not a single address.
func halves(p netip.Prefix) (lower, upper netip.Prefix) {
	bits := p.Bits()
	addr := p.Addr().AsSlice()
	addr[bits/8] |= 0x80 >> (bits % 8)
	second, _ := netip.AddrFromSlice(addr)
	return netip.PrefixFrom(p.Addr(), bits+1), netip.PrefixFrom(second, bits+1)
}

// include reports whether all addresses of the others stay as long as there.
func (a addresses) include(others addresses) bool {
	keep := a.keeper()
	for p, until := range others {
		if !keep(p, until) {
			return false
		}
	}
	return true
}

func (a addresses) extend(p netip.Prefix, until time.Time) {
	if !a.has(p, until) {
		a[p] = until
	}
}

func (a addresses) extendAll(others addresses) {
	for p, until := range others {
		a.extend(p, until)
	}
}

// waiting is the error of a set that depends on the gap.
func (gap routingGap) waiting(g *RuleSet) error {
	return fmt.Errorf("group %s, which has the same addresses, has to wait: %w", g.IDValue(), gap.cause())
}

func (gap routingGap) cause() error {
	cause := "the rollback has not finished"
	if state := gap.set.restoreState.Load(); state != nil {
		cause = state.err
	}
	return fmt.Errorf("%q (%s) is not restored yet: %s", gap.set.DisplayName(), gap.set.IDValue(), cause)
}

// gaps returns those of the sets that wait for recovery, except for the sets of
// an edit. committed tells whether the kernel has the desired firewall state.
func (a *App) gaps(edit []ruleSetChange, committed bool) (gaps []routingGap) {
	for _, g := range a.ruleSetSnapshotLocked() {
		if g.restoreState.Load() == nil || slices.ContainsFunc(edit, func(c ruleSetChange) bool { return c.set == g }) {
			continue
		}
		if missing := g.missing(committed); len(missing) != 0 {
			gaps = append(gaps, routingGap{g, missing})
		}
	}
	return gaps
}

// missing returns what the set should route according to its model, but does not
// because of a failure, or not for long enough. A set that holds its traffic is
// complete.
func (g *RuleSet) missing(committed bool) addresses {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.ConfiguredEnabled() {
		return nil
	}
	active := committed && g.linked() && (!g.ipsetToLink.Direct() || g.ipsetToLink.Interface() == netfilterTools.Direct)
	if active && g.has(g.Model()) {
		return nil
	}
	var present addresses
	if active {
		present, _ = g.ipset.List()
	}
	missing := g.entries(g.model.Load())
	maps.DeleteFunc(missing, present.keeper())
	return missing
}

// contents returns the addresses in the kernel, for both modes.
func (g *RuleSet) contents() (addresses, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	all := make(addresses)
	for _, ipset := range []*netfilterTools.IPSet{g.ipset, g.stale.ipset} {
		if ipset == nil {
			continue
		}
		present, err := ipset.List()
		if err != nil {
			return nil, fmt.Errorf("list the addresses of group %s: %w", g.IDValue(), err)
		}
		all.extendAll(present)
	}
	return all, nil
}

// checkGaps returns an error if the change would send addresses of a gap to WAN
// or to a wrong VPN: the set loses them, now or earlier than before, or it gets
// or releases them, although the set of the gap decides about them. order is that
// after the edit.
func (c ruleSetChange) checkGaps(gaps []routingGap, order []*RuleSet) error {
	if len(gaps) == 0 {
		return nil
	}
	lost, err := c.set.contents()
	if err != nil {
		return err
	}
	var wanted addresses
	if c.model.Enable {
		wanted = c.set.entries(newRuleSetModel(c.model))
	}
	keep := wanted.keeper()
	maps.DeleteFunc(lost, keep)
	for _, gap := range gaps {
		if gap.set == c.set {
			continue
		}
		touched := common(lost, gap.missing)
		maps.DeleteFunc(touched, keep) // The set may lose only the rest of a subnet.
		if c.model.Interface != netfilterTools.Blackhole && !c.decidesBefore(gap.set, order) {
			maps.Copy(touched, common(wanted, gap.missing))
		}
		if len(touched) != 0 {
			return gap.waiting(c.set)
		}
	}
	return nil
}

// decidesBefore compares the priority for addresses that belong to both sets.
func (c ruleSetChange) decidesBefore(g *RuleSet, order []*RuleSet) bool {
	switch {
	case isDirect(c.model.Interface):
		return true
	case isDirect(g.RouteInterface()):
		return false
	case c.set.subscription != g.subscription:
		return g.subscription
	}
	return slices.Index(order, c.set) > slices.Index(order, g)
}

// common returns the addresses that belong to both, as prefixes of either, and until
// when the first one has them.
func common(a, b addresses) addresses {
	all := slices.AppendSeq(slices.Collect(maps.Keys(a)), maps.Keys(b))
	slices.SortFunc(all, netip.Prefix.Compare)
	both := make(addresses)
	// Prefixes are nested or disjoint, and a wider one comes first.
	var lastA, lastB netip.Prefix
	for _, p := range all {
		if _, ok := a[p]; ok && !lastA.Overlaps(p) {
			lastA = p
		}
		if _, ok := b[p]; ok && !lastB.Overlaps(p) {
			lastB = p
		}
		if lastA.Overlaps(p) && lastB.Overlaps(p) {
			both[p] = a[lastA] // Only single addresses are temporary.
		}
	}
	return both
}

// usedInterface returns that in the kernel, which is a blackhole for a set that
// holds its traffic.
func (g *RuleSet) usedInterface() string {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.linked() {
		return ""
	}
	return g.ipsetToLink.Interface()
}

// holdBehindGaps holds the traffic of VPN sets that would otherwise get what a
// blackhole lacks: the user wants it blocked. They wait until the blackhole is
// restored. Behind another VPN set, a healthy one goes on working.
func (a *App) holdBehindGaps(now time.Time) error {
	var errs []error
	wanted := make(map[*RuleSet]addresses)
	for _, gap := range a.gaps(nil, !a.routingOrderPending.Load()) {
		for _, g := range a.behindBlackhole(gap.set) {
			if wanted[g] == nil {
				wanted[g] = g.entries(g.model.Load())
			}
			if len(common(wanted[g], gap.missing)) != 0 {
				errs = append(errs, g.holdBehind(gap, now))
			}
		}
	}
	return errors.Join(errs...)
}

// holdBehindAddress does the same as soon as a DNS answer brings a new address
// for a blackhole that waits: clients may know it by another name. It reports false
// if that needs the exclusive lock.
func (a *App) holdBehindAddress(blackhole *RuleSet, addr netip.Addr, exclusive bool) bool {
	serving := a.servingBehind(blackhole, addr)
	if len(serving) != 0 && !exclusive {
		return false
	}
	var errs []error
	for _, g := range serving {
		errs = append(errs, g.holdBehind(routingGap{set: blackhole}, time.Now()))
	}
	if err := errors.Join(errs...); err != nil {
		log.Warn().Err(err).Str("address", addr.String()).Msg("routing is suspended")
		if errors.Is(err, netfilterTools.ErrCommit) {
			a.repairFirewall()
		}
	}
	return true
}

// servingBehind returns the VPN sets that have an address which a waiting
// blackhole should have.
func (a *App) servingBehind(blackhole *RuleSet, addr netip.Addr) []*RuleSet {
	if blackhole.restoreState.Load() == nil {
		return nil
	}
	return slices.DeleteFunc(a.behindBlackhole(blackhole), func(g *RuleSet) bool {
		found, err := g.contains(addr)
		return !found && err == nil
	})
}

// behindBlackhole returns the sets that send traffic to a VPN and get only what
// the blackhole does not take. For another set there are none.
func (a *App) behindBlackhole(blackhole *RuleSet) (behind []*RuleSet) {
	if !blackhole.ConfiguredEnabled() || blackhole.RouteInterface() != netfilterTools.Blackhole {
		return nil
	}
	for _, order := range [][]*RuleSet{a.userRuleSets, a.subscriptionRuleSets} {
		for _, g := range order {
			used := g.usedInterface()
			if used == "" || isDirect(used) || used == netfilterTools.Blackhole || (ruleSetChange{g, g.Model()}).decidesBefore(blackhole, order) {
				continue
			}
			behind = append(behind, g)
		}
	}
	return behind
}

func (g *RuleSet) holdBehind(gap routingGap, now time.Time) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	err := errors.Join(gap.waiting(g), g.setRoute.block())
	if g.restoreState.Load() == nil {
		g.recordRestoreFailure(err, now)
	}
	return err
}

// wantedAddresses tells quickly whether the rules of a set ask for an address.
type wantedAddresses struct {
	model   *ruleSetModel
	until   addresses
	lengths []int // of these prefixes
}

func newWantedAddresses(model *ruleSetModel, entries addresses) *wantedAddresses {
	w := &wantedAddresses{model: model, until: make(addresses, len(entries))}
	for p, until := range entries {
		w.add(p, until)
	}
	return w
}

func (w *wantedAddresses) add(p netip.Prefix, until time.Time) {
	w.until.extend(p, until)
	if !slices.Contains(w.lengths, p.Bits()) {
		w.lengths = append(w.lengths, p.Bits())
	}
}

func (w *wantedAddresses) contain(addr netip.Addr) bool {
	entries, _ := w.find(addr)
	return len(entries) != 0
}

// find returns the entries that have the address now, and until when the last one
// does.
func (w *wantedAddresses) find(addr netip.Addr) (entries []netip.Prefix, until time.Time) {
	for _, bits := range w.lengths {
		p, err := addr.Prefix(bits)
		if err != nil {
			continue
		}
		end, found := w.until[p]
		if !found || !end.IsZero() && !time.Now().Before(end) {
			continue
		}
		if entries = append(entries, p); len(entries) == 1 || end.IsZero() || !until.IsZero() && end.After(until) {
			until = end
		}
	}
	return entries, until
}

// checkEdit rejects an edit of the routing that depends on a set that cannot be
// restored now. It changes nothing but what waits for recovery. order is that of
// the tier after the edit. A new order may let another set decide about any
// address of a gap, so it has to wait.
func (a *App) checkEdit(edit []ruleSetChange, order []*RuleSet, reordered bool) error {
	check := func() error {
		gaps := a.gaps(edit, !a.routingOrderPending.Load())
		for _, c := range edit {
			if err := c.checkGaps(gaps, order); err != nil {
				return err
			}
		}
		for _, gap := range gaps {
			// Groups decide before every subscription, whatever their order.
			if reordered && (order[0].subscription || !gap.set.subscription) {
				return fmt.Errorf("the order cannot change now: %w", gap.cause())
			}
		}
		return nil
	}
	if check() == nil {
		return nil
	}
	_ = a.restoreRuleSetsLocked(time.Now(), false) // Whatever still fails is in the result.
	return check()
}
