package magitrickle

import (
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"

	"magitrickle/utils/netfilterTools"
)

// routingGap is a set that waits for recovery and the addresses that it should
// route, but does not. They go where the other sets send them: without any, to
// WAN. The sets that hold them must neither lose nor release them until the gap
// is closed.
type routingGap struct {
	set     *RuleSet
	missing addresses
}

type addresses = map[netip.Prefix]netfilterTools.IPSetTimeout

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
// because of a failure. A set that holds its traffic is complete.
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
	missing := g.entries(g.model.Load())
	if active {
		if present, err := g.ipset.List(); err == nil {
			maps.DeleteFunc(missing, func(p netip.Prefix, _ netfilterTools.IPSetTimeout) bool {
				_, found := present[p]
				return found
			})
		}
	}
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
		maps.Copy(all, present)
	}
	return all, nil
}

// checkGaps returns an error if the change would send addresses of a gap to WAN
// or to a wrong VPN: the set loses them, or it gets or releases them, although
// the set of the gap decides about them. order is that after the change.
func (c ruleSetChange) checkGaps(gaps []routingGap, order []*RuleSet) error {
	if len(gaps) == 0 {
		return nil
	}
	present, err := c.set.contents()
	if err != nil {
		return err
	}
	var wanted addresses
	if c.model.Enable {
		wanted = c.set.entries(newRuleSetModel(c.model))
	}
	for _, gap := range gaps {
		if gap.set == c.set {
			continue
		}
		touched := make(addresses)
		if !isDirect(gap.set.RouteInterface()) { // Its addresses may go to WAN.
			maps.Copy(touched, present)
		}
		if c.model.Interface == netfilterTools.Blackhole || c.decidesBefore(gap.set, order) {
			for p := range wanted {
				delete(touched, p)
			}
		} else {
			maps.Copy(touched, wanted)
		}
		if overlap(touched, gap.missing) {
			cause := "" // of the gap
			if state := gap.set.restoreState.Load(); state != nil {
				cause = state.err
			}
			return fmt.Errorf("group %s has to wait until %q (%s), which has the same addresses, is restored: %s",
				c.set.IDValue(), gap.set.DisplayName(), gap.set.IDValue(), cause)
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

// overlap reports whether any address belongs to both.
func overlap(a, b addresses) bool {
	all := slices.AppendSeq(slices.Collect(maps.Keys(a)), maps.Keys(b))
	slices.SortFunc(all, netip.Prefix.Compare)
	// Prefixes are nested or disjoint, and a wider one comes first.
	var lastA, lastB netip.Prefix
	for _, p := range all {
		if _, ok := a[p]; ok && !lastA.Overlaps(p) {
			lastA = p
		}
		if _, ok := b[p]; ok && !lastB.Overlaps(p) {
			lastB = p
		}
		if lastA.Overlaps(lastB) {
			return true
		}
	}
	return false
}

// checkEdit rejects an edit of the routing that depends on a set that cannot be
// restored now. It changes nothing but what waits for recovery.
func (a *App) checkEdit(edit []ruleSetChange, order []*RuleSet) error {
	check := func() error {
		gaps := a.gaps(edit, !a.routingOrderPending.Load())
		for _, c := range edit {
			if err := c.checkGaps(gaps, order); err != nil {
				return err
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
