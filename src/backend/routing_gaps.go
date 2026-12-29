package magitrickle

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"time"

	"magitrickle/models"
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

// waiting is the error of a set that depends on the gap.
func (gap routingGap) waiting(g *RuleSet) error {
	cause := ""
	if state := gap.set.restoreState.Load(); state != nil {
		cause = state.err
	}
	return fmt.Errorf("group %s has to wait until %q (%s), which has the same addresses, is restored: %s",
		g.IDValue(), gap.set.DisplayName(), gap.set.IDValue(), cause)
}

// lasts reports whether an entry stays at least as long as another one, up to
// the rounding of their timeouts. Without a timeout it stays forever.
func lasts(timeout, other netfilterTools.IPSetTimeout) bool {
	const rounding = 2
	return timeout == nil || other != nil && uint64(*timeout)+rounding >= uint64(*other)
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
	missing := g.entries(g.model.Load())
	if active {
		if present, err := g.ipset.List(); err == nil {
			maps.DeleteFunc(missing, func(p netip.Prefix, wanted netfilterTools.IPSetTimeout) bool {
				timeout, found := present[p]
				return found && lasts(timeout, wanted)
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
		retainSubnets(all, present)
	}
	return all, nil
}

// checkGaps returns an error if the change would send addresses of a gap to WAN
// or to a wrong VPN: the set loses them, now or earlier than before, or it gets
// or releases them, although the set of the gap decides about them. changes are
// all of the edit, order is that after them.
func (c ruleSetChange) checkGaps(gaps []routingGap, changes []ruleSetChange, order []*RuleSet) error {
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
	for p, timeout := range wanted {
		if lasts(timeout, lost[p]) {
			delete(lost, p)
		}
	}
	for _, gap := range gaps {
		if gap.set == c.set {
			continue
		}
		touched := common(lost, gap.missing)
		if len(touched) != 0 && isDirect(gap.set.RouteInterface()) {
			// They may go to WAN, but not to the VPN of another set.
			touched = common(touched, c.set.app.servedByVPN(changes, c.set))
		}
		if c.model.Interface != netfilterTools.Blackhole && !c.decidesBefore(gap.set, order) {
			maps.Copy(touched, common(wanted, gap.missing))
		}
		if len(touched) != 0 {
			return gap.waiting(c.set)
		}
	}
	return nil
}

// servedByVPN returns the addresses that sets other than except send to a VPN
// after the changes.
func (a *App) servedByVPN(changes []ruleSetChange, except *RuleSet) addresses {
	served := make(addresses)
	add := func(g *RuleSet, model *models.Group) {
		if g != except && model.Enable && !isDirect(model.Interface) && model.Interface != netfilterTools.Blackhole {
			maps.Copy(served, g.entries(newRuleSetModel(model)))
		}
	}
	for _, c := range changes {
		add(c.set, c.model)
	}
	for _, g := range a.ruleSetSnapshotLocked() {
		if !slices.ContainsFunc(changes, func(c ruleSetChange) bool { return c.set == g }) {
			add(g, g.Model())
		}
	}
	return served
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

// common returns the addresses that belong to both, as prefixes of either.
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
			both[p] = nil
		}
	}
	return both
}

// checkOrder returns an error if a new order of a tier would send addresses of a
// gap to a wrong VPN: a set gets ahead of another one with these addresses, or
// falls behind the set of the gap. previous is the order before the edit.
func (a *App) checkOrder(gaps []routingGap, edit []ruleSetChange, previous, order []*RuleSet) error {
	if len(gaps) == 0 {
		return nil
	}
	type member struct {
		ruleSetChange
		was     int    // its former place
		used    string // the interface before the edit
		present addresses
		unknown bool // any address may be present
	}
	var members []member
	for _, g := range order {
		m := member{was: slices.Index(previous, g), used: g.usedInterface()}
		if m.was < 0 || m.used == "" {
			continue // Not in the kernel.
		}
		if i := slices.IndexFunc(edit, func(c ruleSetChange) bool { return c.set == g }); i >= 0 {
			m.ruleSetChange = edit[i]
		} else {
			model := *g.Model()
			model.Interface = m.used // A set that waits may hold its traffic.
			m.ruleSetChange = ruleSetChange{g, &model}
		}
		var err error
		m.present, err = g.contents()
		m.unknown = err != nil
		members = append(members, m)
	}
	for _, gap := range gaps {
		was := slices.Index(previous, gap.set)
		held := make([]addresses, len(members))
		for i, m := range members {
			if held[i] = gap.missing; !m.unknown {
				held[i] = common(m.present, gap.missing)
			}
			if len(held[i]) == 0 || !m.model.Enable || m.model.Interface == netfilterTools.Blackhole || m.decidesBefore(gap.set, order) {
				continue
			}
			if was >= 0 && m.was > was {
				return gap.waiting(m.set)
			}
			for j, other := range members[:i] {
				if m.was < other.was && m.model.Interface != other.used && len(common(held[i], held[j])) != 0 {
					return gap.waiting(m.set)
				}
			}
		}
	}
	return nil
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
	gaps := slices.DeleteFunc(a.gaps(nil, !a.routingOrderPending.Load()), func(gap routingGap) bool {
		return gap.set.RouteInterface() != netfilterTools.Blackhole
	})
	if len(gaps) == 0 {
		return nil
	}
	var errs []error
	for _, order := range [][]*RuleSet{a.userRuleSets, a.subscriptionRuleSets} {
		for _, g := range order {
			c := ruleSetChange{g, g.Model()}
			if used := g.usedInterface(); used == "" || isDirect(used) || used == netfilterTools.Blackhole {
				continue
			}
			wanted := g.entries(g.model.Load())
			for _, gap := range gaps {
				if !c.decidesBefore(gap.set, order) && len(common(wanted, gap.missing)) != 0 {
					errs = append(errs, g.holdBehind(gap, now))
					break
				}
			}
		}
	}
	return errors.Join(errs...)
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

// checkEdit rejects an edit of the routing that depends on a set that cannot be
// restored now. It changes nothing but what waits for recovery. previous and
// order are the sets of the tier before and after the edit.
func (a *App) checkEdit(edit []ruleSetChange, previous, order []*RuleSet, reordered bool) error {
	check := func() error {
		gaps := a.gaps(edit, !a.routingOrderPending.Load())
		for _, c := range edit {
			if err := c.checkGaps(gaps, edit, order); err != nil {
				return err
			}
		}
		if reordered {
			return a.checkOrder(gaps, edit, previous, order)
		}
		return nil
	}
	if check() == nil {
		return nil
	}
	_ = a.restoreRuleSetsLocked(time.Now(), false) // Whatever still fails is in the result.
	return check()
}
