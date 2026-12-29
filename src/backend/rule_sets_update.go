package magitrickle

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"magitrickle/models"
	"magitrickle/rulesets"
	"magitrickle/utils/intID"

	"github.com/rs/zerolog/log"
)

// Only failed rollbacks are retried. Healthy sets and routing choices are not
// rebuilt, and a suspended route is released only after both families restore.
func (a *App) retryRoutingRestores(now time.Time) error {
	return a.restoreRuleSets(func(g *RuleSet) error { return g.retryRestore(now) })
}

func (a *App) restoreRuleSets(restore func(*RuleSet) error) error {
	if !a.routingRestoresPending.Load() {
		return nil
	}
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	var errs []error
	pending := false
	for _, sets := range [][]*RuleSet{a.userRuleSets, a.subscriptionRuleSets} {
		tried := false
		for _, g := range sets {
			before := g.restoreState.Load()
			if err := restore(g); err != nil {
				errs = append(errs, fmt.Errorf("restore routing for %s: %w", g.RuntimeKey(), err))
			}
			after := g.restoreState.Load()
			pending = pending || after != nil
			tried = tried || after != before
		}
		if tried {
			// A set that was linked again is the last in its tier, even if it
			// is still suspended.
			if err := a.orderRuleSets(sets, sets[0].subscription); err != nil {
				a.repairFirewall()
				errs = append(errs, fmt.Errorf("restore routing order: %w", err))
			}
		}
	}
	a.droppedRuleSets = slices.DeleteFunc(a.droppedRuleSets, func(g *RuleSet) bool {
		if err := restore(g); err != nil {
			errs = append(errs, fmt.Errorf("remove what is left of %s: %w", g.RuntimeKey(), err))
		}
		return g.restoreState.Load() == nil
	})
	a.routingRestoresPending.Store(pending || len(a.droppedRuleSets) != 0)
	return errors.Join(errs...)
}

// createRuleSet builds a set for a new group or subscription. Its chains and
// ipsets have the names of an earlier set with the same ID, which must be gone.
func (a *App) createRuleSet(spec rulesets.Spec) (*RuleSet, error) {
	for i, old := range a.droppedRuleSets {
		if old.RuntimeKey() == spec.RuntimeKey {
			if err := old.restoreNow(); err != nil {
				return nil, fmt.Errorf("remove what is left of %s: %w", spec.RuntimeKey, err)
			}
			a.droppedRuleSets = slices.Delete(a.droppedRuleSets, i, i+1)
			break
		}
	}
	return newRuleSet(spec, a), nil
}

// dropRuleSet removes a new set that could not be added. If even that fails,
// the set is kept aside: its ipsets, rules and routes are removed later.
func (a *App) dropRuleSet(g *RuleSet) error {
	off := *g.Model()
	off.Enable = false
	err := g.restoreModel(&off, a.enabled.Load())
	if err != nil {
		a.droppedRuleSets = append(a.droppedRuleSets, g)
	}
	return err
}

// orderRuleSets sets the priorities within a tier. A set that could not be
// restored has no chain to jump to, and a jump to it would fail every commit.
func (a *App) orderRuleSets(sets []*RuleSet, subscription bool) error {
	if !a.enabled.Load() {
		return nil
	}
	var keys []string
	for _, g := range sets {
		g.locker.Lock()
		if g.ConfiguredEnabled() && g.linked() && !g.ipsetToLink.Direct() {
			keys = append(keys, g.RuntimeKey())
		}
		g.locker.Unlock()
	}
	err := a.nfHelper.SetRoutingOrder(keys, subscription)
	a.routingOrderPending.Store(err != nil)
	return err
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
		found, err := g.covers(addr)
		switch {
		case err != nil:
			return fmt.Errorf("group %s: %w", g.IDValue(), err)
		case !found:
		case g.restoreState.Load() != nil:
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

// Caller holds stateMu. Reuse live sets by ID, prepare additions first and
// remove obsolete sets last. Sets that stay the same are left alone, both here
// and in a rollback.
func (a *App) reconcileRuleSets(previous []*RuleSet, specs []rulesets.Spec, subscription bool) ([]*RuleSet, error) {
	existing := make(map[intID.ID]*RuleSet, len(previous))
	oldModels := make(map[*RuleSet]*models.Group, len(previous))
	for _, g := range previous {
		existing[g.IDValue()] = g
		oldModels[g] = g.Model()
	}
	seen := make(map[intID.ID]bool, len(specs))
	same := make(map[*RuleSet]bool, len(specs))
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
		} else {
			same[g] = sameSet(oldModels[g], modelFromSpec(spec))
		}
		next = append(next, g)
	}
	rollback := func(cause error) ([]*RuleSet, error) {
		a.routingOrderPending.Store(true) // until orderRuleSets below
		errs := []error{cause}
		for _, g := range next {
			if oldModels[g] == nil {
				errs = append(errs, a.dropRuleSet(g))
			}
		}
		for _, g := range previous {
			if same[g] {
				g.keepRouting(oldModels[g])
			} else {
				errs = append(errs, g.restoreModel(oldModels[g], a.enabled.Load()))
			}
		}
		errs = append(errs, a.orderRuleSets(previous, subscription))
		// Some of these commits may have failed too.
		a.repairFirewall()
		return nil, errors.Join(errs...)
	}
	// New targets must exist before a previous set can stop matching. When
	// several existing lists change, retain their old addresses until all new
	// memberships are ready. Ordinary single-subscription refreshes need one swap.
	changed := 0
	for i, g := range next {
		if old := oldModels[g]; old != nil && !sameRules(old.Rules, modelFromSpec(specs[i]).Rules) {
			changed++
		}
		old, desired := oldModels[g], modelFromSpec(specs[i])
		if a.enabled.Load() && (old == nil || (!old.Enable && desired.Enable)) {
			if err := g.updateModel(desired); err != nil {
				return rollback(err)
			}
			if err := g.Enable(); err != nil {
				return rollback(err)
			}
		}
	}
	for i, g := range next {
		if oldModels[g] != nil && !same[g] {
			if err := g.prepareUpdate(modelFromSpec(specs[i]), changed > 1); err != nil {
				return rollback(err)
			}
		}
	}
	for i, g := range next {
		if same[g] {
			g.keepRouting(modelFromSpec(specs[i]))
			continue
		}
		if err := g.updateModel(modelFromSpec(specs[i])); err != nil {
			return rollback(err)
		}
		if a.enabled.Load() {
			if err := g.Enable(); err != nil {
				return rollback(err)
			}
		}
	}
	for _, g := range previous {
		if !seen[g.IDValue()] {
			if err := g.Disable(); err != nil {
				return rollback(err)
			}
		}
	}
	// Saving does not wait for the next retry of a set that needs recovery, but
	// a failure of that set is not a failure of the edit.
	if a.enabled.Load() {
		for _, g := range next {
			if err := g.restoreNow(); err != nil {
				log.Warn().Err(err).Str("id", g.IDValue().String()).Msg("routing is still suspended")
			}
		}
	}
	if err := a.orderRuleSets(next, subscription); err != nil {
		return rollback(err)
	}
	return next, nil
}
