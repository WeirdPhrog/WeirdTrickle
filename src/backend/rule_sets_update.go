package magitrickle

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"magitrickle/models"
	"magitrickle/rulesets"
	"magitrickle/utils/intID"
	"magitrickle/utils/netfilterTools"

	"github.com/rs/zerolog/log"
)

// Only failed rollbacks are retried. Healthy sets and routing choices are not
// rebuilt, and a suspended route is released only after both families restore.
// All sets of a tier that wait are tried together: one may still hold the
// addresses that another one has to get back first.
func (a *App) retryRoutingRestores(now time.Time) error {
	if !a.routingRestoresPending.Load() {
		return nil
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.restoreTiersLocked(now, true, func(state *routingRestoreState) bool { return !now.Before(state.next) })
}

// restoreSuspended does not wait for the next retry. A failure does not delay it.
func (a *App) restoreSuspended() error {
	if !a.routingRestoresPending.Load() {
		return nil
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.restoreRuleSetsLocked(time.Now(), false)
}

func (a *App) restoreRuleSetsLocked(now time.Time, backoff bool) error {
	return a.restoreTiersLocked(now, backoff, func(*routingRestoreState) bool { return true })
}

// restoreTiersLocked restores each tier that has a due set. After a success the
// other tier is due as well, because its sets may have waited for that.
func (a *App) restoreTiersLocked(now time.Time, backoff bool, due func(*routingRestoreState) bool) error {
	var errs [2]error
	restore := func(subscription bool, due func(*routingRestoreState) bool) (restored bool) {
		sets, err := a.userRuleSets, &errs[0]
		if subscription {
			sets, err = a.subscriptionRuleSets, &errs[1]
		}
		if !slices.ContainsFunc(slices.Concat(sets, a.droppedRuleSets), func(g *RuleSet) bool {
			state := g.restoreState.Load()
			return g.subscription == subscription && state != nil && due(state)
		}) {
			return false
		}
		*err = a.restorePending(sets, subscription, now, backoff)
		return *err == nil
	}
	always := func(*routingRestoreState) bool { return true }
	if restore(false, due) {
		restore(true, always)
	} else if restore(true, due) {
		restore(false, always)
	}
	a.updateRestoresPending()
	return errors.Join(errs[:]...)
}

func (a *App) updateRestoresPending() {
	a.routingRestoresPending.Store(len(a.droppedRuleSets) != 0 || slices.ContainsFunc(a.ruleSetSnapshotLocked(), func(g *RuleSet) bool {
		return g.restoreState.Load() != nil
	}))
}

// restorePending restores the sets of a tier that wait for it, and removes what
// is left of dropped ones.
func (a *App) restorePending(sets []*RuleSet, subscription bool, now time.Time, backoff bool) error {
	var changes []ruleSetChange
	for _, g := range slices.Concat(sets, a.droppedRuleSets) {
		if g.subscription != subscription || g.restoreState.Load() == nil {
			continue
		}
		if !a.enabled.Load() {
			g.restoreState.Store(nil)
			continue
		}
		changes = append(changes, ruleSetChange{g, g.Model()})
	}
	var err error
	if len(changes) != 0 {
		err = a.restore(changes, sets, subscription, false, now, backoff)
	}
	a.droppedRuleSets = slices.DeleteFunc(a.droppedRuleSets, func(g *RuleSet) bool { return g.restoreState.Load() == nil })
	return err
}

// createRuleSet builds a set for a new group or subscription. Its chains and
// ipsets have the names of an earlier set with the same ID, which must be gone.
// A failed reload returns to the one that it has removed.
func (a *App) createRuleSet(spec rulesets.Spec) (*RuleSet, error) {
	left := func(g *RuleSet) bool { return g.RuntimeKey() == spec.RuntimeKey }
	if i := slices.IndexFunc(a.editedRuleSets, left); i >= 0 {
		return a.editedRuleSets[i], nil
	}
	if slices.ContainsFunc(a.droppedRuleSets, left) {
		err := a.restoreRuleSetsLocked(time.Now(), false)
		if slices.ContainsFunc(a.droppedRuleSets, left) {
			return nil, fmt.Errorf("remove what is left of %s: %w", spec.RuntimeKey, err)
		}
	}
	return newRuleSet(spec, a), nil
}

func (a *App) setRoutingOrder(sets []*RuleSet, subscription bool) error {
	err := a.nfHelper.SetRoutingOrder(tierKeys(sets), subscription)
	a.routingOrderPending.Store(err != nil)
	return err
}

func tierKeys(sets []*RuleSet) []string {
	keys := make([]string, len(sets))
	for i, g := range sets {
		keys[i] = g.RuntimeKey()
	}
	return keys
}

// checkRouting rejects a DNS answer that would be routed wrongly after a failed
// edit: a set with this address waits for recovery, or the address belongs to
// several sets of a tier, whose last one decides, and their order in the kernel
// is uncertain. Names do not matter, because subnets apply to every address.
func (a *App) checkRouting(ip net.IP) error {
	ordered := !a.routingOrderPending.Load()
	if ordered && !a.routingRestoresPending.Load() {
		return nil
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return fmt.Errorf("invalid address %s", ip)
	}
	a.stateMu.RLock()
	sets := append(a.ruleSetSnapshotLocked(), a.droppedRuleSets...)
	a.stateMu.RUnlock()
	groups, subscriptions := 0, 0
	for _, g := range sets {
		pending := g.restoreState.Load() != nil
		if ordered && !pending {
			continue // Healthy sets are read only to compare their order.
		}
		found, err := g.covers(addr)
		switch {
		case err != nil:
			return fmt.Errorf("group %s: %w", g.IDValue(), err)
		case !found:
		case pending:
			return fmt.Errorf("group %s: routing is not ready", g.IDValue())
		case g.subscription:
			subscriptions++
		default:
			groups++
		}
	}
	if !ordered && (groups > 1 || groups == 0 && subscriptions > 1) {
		return errors.New("the order of routing is not restored yet")
	}
	return nil
}

var errWaiting = errors.New("waiting until other sets are restored")

// ruleSetChange is a set with the model that it has to get. A disabled model
// removes the routes of the set.
type ruleSetChange struct {
	set   *RuleSet
	model *models.Group
}

func (c ruleSetChange) toDirect() bool { return c.model.Enable && isDirect(c.model.Interface) }

// applyChanges changes sets of one tier so that at any moment every address is
// routed as before the edit, as after it, or not at all:
//
//  1. Direct exemptions are added. They decide before both tiers.
//  2. VPN sets get their additions, the last set of the tier first, because the
//     last match decides. A set whose interface changes holds its traffic.
//  3. VPN sets lose what they must not have, the first one first.
//  4. Direct exemptions are removed.
//
// The changes follow the order of the tier, which must suit both the old and the
// new state. If the edit reorders sets, there is no such order: then all changed
// sets hold their traffic until the new order is in place.
//
// An edit stops at the first error. While it is undone, every set is restored as
// far as possible, but nothing is taken from VPN sets before the firewall knows
// what all sets have back, and a set neither loses nor releases addresses that
// another one still lacks. A VPN set that must keep other addresses holds its
// traffic from then on, before the next one changes. The result has the errors
// of each set and that of the commit between the steps.
func (a *App) applyChanges(changes []ruleSetChange, order []*RuleSet, subscription, reordered, restoring bool) (failed map[*RuleSet]error, uncommitted error) {
	failed = make(map[*RuleSet]error)
	run := func(c ruleSetChange, step func() error) {
		if len(failed) != 0 && !restoring {
			return
		}
		if err := step(); err != nil {
			failed[c.set] = errors.Join(failed[c.set], err)
		}
	}
	// Other sets may need what one of them has.
	keepOld := restoring || reordered || len(changes) > 1 || a.reloading
	var gaps []routingGap     // An edit does not even start if it depends on one.
	var unlinked []routingGap // The kernel may lack the rules until the next commit.
	if restoring {
		gaps = a.gaps(changes, true)
	}
	prepare := func(c ruleSetChange) {
		block := reordered || c.checkGaps(slices.Concat(gaps, unlinked), changes, order) != nil
		run(c, func() error { return c.set.prepare(c.model, keepOld, block, restoring) })
		if restoring {
			if missing := c.set.missing(true); len(missing) != 0 {
				gaps = append(gaps, routingGap{c.set, missing})
			}
			if errors.Is(failed[c.set], netfilterTools.ErrCommit) {
				unlinked = append(unlinked, routingGap{c.set, c.set.missing(false)})
			}
		}
	}
	if !reordered {
		a.nfHelper.PlanRoutingOrder(tierKeys(order), subscription)
	}
	for _, c := range changes {
		if c.toDirect() {
			prepare(c)
		}
	}
	for _, c := range slices.Backward(changes) {
		if !c.toDirect() {
			prepare(c)
		}
	}
	if len(failed) != 0 && !restoring {
		return failed, nil
	}
	waitAll := false
	if reordered || restoring {
		uncommitted = a.setRoutingOrder(order, subscription)
		if uncommitted != nil && !restoring {
			return failed, uncommitted
		}
		// Without sets to get something back, the others may go all the same.
		waitAll = uncommitted != nil && slices.ContainsFunc(changes, func(c ruleSetChange) bool { return c.model.Enable })
	}
	ready := true
	unprepared := failed // finish checks and repeats whatever has failed before.
	failed = make(map[*RuleSet]error)
	for _, c := range changes {
		gap := c.checkGaps(gaps, changes, order)
		if waitAll || (!ready || gap != nil) && c.set.mustWait(gap != nil) {
			failed[c.set] = errors.Join(unprepared[c.set], cmp.Or(gap, errWaiting))
		} else {
			run(c, func() error { return c.set.finish(false, restoring) })
		}
		if restoring && failed[c.set] != nil {
			held, err := c.set.hold(false)
			failed[c.set] = errors.Join(failed[c.set], err)
			ready = ready && held
		}
	}
	for _, c := range changes {
		run(c, func() error { return c.set.finish(true, restoring) })
	}
	return failed, uncommitted
}

// restore returns sets to their models, whatever a failed edit has done to them.
// Those that cannot be restored now are suspended and retried later.
func (a *App) restore(changes []ruleSetChange, order []*RuleSet, subscription, reordered bool, now time.Time, backoff bool) error {
	a.routingOrderPending.Store(true) // until the order is committed
	for _, c := range changes {
		c.set.locker.Lock()
		c.set.suspendAfter(errors.New("routing is being restored"))
		c.set.locker.Unlock()
	}
	failed, uncommitted := a.applyChanges(changes, order, subscription, reordered, true)
	var errs []error
	for _, c := range changes {
		err := errors.Join(uncommitted, failed[c.set])
		if err == nil {
			c.set.restoreState.Store(nil)
			continue
		}
		err = c.set.suspend(err, now)
		errs = append(errs, fmt.Errorf("restore routing for %s: %w", c.set.RuntimeKey(), err))
	}
	err := errors.Join(append(errs, a.holdBehindGaps(now))...)
	// After a failure of the firewall the event loop soon commits again and then
	// repeats the restoration once, without backoff. If that fails too, the sets
	// wait for their next retry, unless the kernel still lacks some rules. Other
	// failures always wait: a retry may have to rebuild large sets.
	if errors.Is(errors.Join(uncommitted, err), netfilterTools.ErrCommit) && (backoff || a.nfHelper.Commit() != nil) {
		a.repairFirewall()
	}
	return err
}

// mergeOrder returns next together with the sets that only previous has, in an
// order that suits both. If the sets in common have changed places, there is no
// such order, and that of next is kept.
func mergeOrder(previous, next []*RuleSet) (merged []*RuleSet, reordered bool) {
	place := make(map[*RuleSet]int, len(previous))
	for i, g := range previous {
		place[g] = i
	}
	kept := make(map[*RuleSet]bool, len(next))
	for _, g := range next {
		kept[g] = true
	}
	from := 0
	for _, g := range next {
		if i, ok := place[g]; ok {
			reordered = reordered || i < from
			for ; from <= i; from++ {
				if !kept[previous[from]] {
					merged = append(merged, previous[from])
				}
			}
		}
		merged = append(merged, g)
	}
	for _, g := range previous[from:] {
		if !kept[g] {
			merged = append(merged, g)
		}
	}
	return merged, reordered
}

// Caller holds stateMu. Live sets are reused by ID. Sets that stay the same are
// left alone, both here and in a rollback. undo tells that the specs return to
// earlier settings after a failure elsewhere. That is not refused: whatever
// cannot be restored now waits for recovery, as after a rollback.
func (a *App) reconcileRuleSets(previous []*RuleSet, specs []rulesets.Spec, subscription, undo bool) ([]*RuleSet, error) {
	existing := make(map[intID.ID]*RuleSet, len(previous))
	oldModels := make(map[*RuleSet]*models.Group, len(previous))
	for _, g := range previous {
		existing[g.IDValue()] = g
		oldModels[g] = g.Model()
	}
	newModels := make(map[*RuleSet]*models.Group, len(specs))
	seen := make(map[intID.ID]bool, len(specs))
	next := make([]*RuleSet, 0, len(specs))
	for _, spec := range specs {
		if seen[spec.ID] {
			return nil, fmt.Errorf("duplicate rule set %s", spec.ID)
		}
		seen[spec.ID] = true
		g := existing[spec.ID]
		if g == nil {
			var err error
			if g, err = a.createRuleSet(spec); err != nil {
				return nil, err
			}
		}
		newModels[g] = modelFromSpec(spec)
		next = append(next, g)
	}
	if !a.enabled.Load() {
		for _, g := range next {
			g.keepRouting(newModels[g])
		}
		return next, nil
	}

	// Only VPN sets have a place in the tier.
	tier := func(sets []*RuleSet, models map[*RuleSet]*models.Group) []*RuleSet {
		return slices.DeleteFunc(slices.Clone(sets), func(g *RuleSet) bool {
			return !models[g].Enable || isDirect(models[g].Interface)
		})
	}
	oldTier, newTier := tier(previous, oldModels), tier(next, newModels)
	changes := func(order []*RuleSet, from, to map[*RuleSet]*models.Group) (changes []ruleSetChange) {
		listed := make(map[*RuleSet]bool, len(order))
		for _, g := range slices.Concat(order, previous, next) {
			if listed[g] {
				continue
			}
			listed[g] = true
			model := to[g]
			if model == nil {
				model = new(*from[g])
				model.Enable = false
			} else if from[g] != nil && sameSet(from[g], model) {
				g.keepRouting(model)
				continue
			}
			changes = append(changes, ruleSetChange{g, model})
		}
		return changes
	}
	restore := func(changes []ruleSetChange, order []*RuleSet, reordered bool, to map[*RuleSet]*models.Group) error {
		err := a.restore(changes, order, subscription, reordered, time.Now(), true)
		for _, c := range changes {
			if to[c.set] == nil && c.set.restoreState.Load() != nil {
				a.droppedRuleSets = append(a.droppedRuleSets, c.set)
			}
		}
		return err
	}
	rollback := func(cause error) ([]*RuleSet, error) {
		order, reordered := mergeOrder(newTier, oldTier)
		return nil, errors.Join(cause, restore(changes(order, newModels, oldModels), order, reordered, oldModels))
	}
	order, reordered := mergeOrder(oldTier, newTier)
	edited := changes(order, oldModels, newModels)
	if undo {
		if err := restore(edited, order, reordered, newModels); err != nil {
			log.Warn().Err(err).Msg("routing is suspended")
		}
		return next, nil
	}
	if err := a.checkEdit(edited, oldTier, order, reordered); err != nil {
		return nil, err
	}
	defer a.endEdit()
	for _, c := range edited {
		c.set.beginEdit()
		a.editedRuleSets = append(a.editedRuleSets, c.set)
	}
	failed, err := a.applyChanges(edited, order, subscription, reordered, false)
	if err != nil {
		return rollback(err)
	}
	for _, c := range edited {
		if err := failed[c.set]; err != nil {
			return rollback(fmt.Errorf("group %s: %w", c.set.IDValue(), err))
		}
	}
	// Even without a new order this confirms the result of the edit.
	if err := a.setRoutingOrder(next, subscription); err != nil {
		return rollback(err)
	}
	for _, c := range edited {
		c.set.restoreState.Store(nil)
	}
	return next, nil
}

// endEdit destroys the ipsets that a rollback would have needed.
func (a *App) endEdit() {
	if a.reloading {
		return
	}
	for _, g := range a.editedRuleSets {
		g.endEdit()
	}
	a.editedRuleSets = nil
}

// restoreAfterEdit does not wait for the next retry of a set that needs recovery,
// but a failure of that set is not a failure of the edit.
func (a *App) restoreAfterEdit() {
	if err := a.restoreRuleSetsLocked(time.Now(), false); err != nil {
		log.Warn().Err(err).Msg("routing is still suspended")
	}
}
