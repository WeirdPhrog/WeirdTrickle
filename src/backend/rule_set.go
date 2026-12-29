package magitrickle

import (
	"errors"
	"fmt"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"magitrickle/models"
	"magitrickle/rulesets"
	"magitrickle/utils/intID"
	"magitrickle/utils/netfilterTools"

	"github.com/rs/zerolog/log"
	"github.com/vishvananda/netlink"
)

type RuleSet struct {
	runtimeKey   string
	subscription bool
	model        atomic.Pointer[ruleSetModel]

	enabled atomic.Bool
	locker  sync.Mutex

	app *App
	setRoute
	stale        setRoute // the route of the other mode that must go
	restoreState atomic.Pointer[routingRestoreState]
}

// setRoute is the ipset of a rule set and its link to the firewall. Direct and
// VPN routing use different ones: a change of mode prepares the new route and
// only then removes the old one, so neither gets the addresses of the other.
type setRoute struct {
	ipset       *netfilterTools.IPSet
	ipsetToLink *netfilterTools.IPSetToLink
	permanent   map[netip.Prefix]bool
	filled      bool // the ipset has everything that the rules ask for
}

func (g *RuleSet) newRoute(iface string) setRoute {
	name := g.RuntimeKey()
	if isDirect(iface) {
		name += "_d"
	}
	ipset := g.app.nfHelper.IPSet(name)
	return setRoute{ipset: ipset, ipsetToLink: g.app.nfHelper.IPSetToLink(g.RuntimeKey(), iface, ipset, g.subscription)}
}

// remove may be repeated after a failure. The ipset stays as long as a rule may
// refer to it.
func (r *setRoute) remove() error {
	if r.ipsetToLink != nil {
		if err := r.ipsetToLink.Disable(); err != nil {
			return fmt.Errorf("failed to unlink ipset from interface: %w", err)
		}
	}
	if r.ipset != nil {
		if err := r.ipset.Disable(); err != nil {
			log.Warn().Err(err).Msg("an unused ipset is busy; it will be removed later")
		}
	}
	*r = setRoute{}
	return nil
}

type ruleSetModel struct {
	group   *models.Group
	domains models.DomainIndex
}

func (g *RuleSet) Enabled() bool {
	return g.enabled.Load()
}

func newRuleSet(spec rulesets.Spec, app *App) *RuleSet {
	g := &RuleSet{
		runtimeKey:   spec.RuntimeKey,
		subscription: spec.Subscription,
		app:          app,
	}
	g.storeModel(modelFromSpec(spec))
	return g
}

func (g *RuleSet) Model() *models.Group {
	// Published models and their rules are immutable. Updates replace the model.
	return g.model.Load().group
}

func (g *RuleSet) storeModel(group *models.Group) {
	g.model.Store(&ruleSetModel{group: group, domains: models.IndexDomains(group)})
}

// removeUnwanted is for a route that must not come back. If its rules cannot be
// removed now, they do nothing without entries. A direct exemption left behind
// would otherwise take addresses away from other sets.
func (r *setRoute) removeUnwanted() error {
	if r.ipset == nil {
		return nil
	}
	return errors.Join(r.ipset.Flush(), r.remove())
}

func (g *RuleSet) IDValue() intID.ID          { return g.Model().ID }
func (g *RuleSet) RuntimeKey() string         { return g.runtimeKey }
func (g *RuleSet) DisplayName() string        { return g.Model().Name }
func (g *RuleSet) RouteInterface() string     { return g.Model().Interface }
func (g *RuleSet) RuleModels() []*models.Rule { return g.Model().Rules }
func (g *RuleSet) ConfiguredEnabled() bool    { return g.Model().Enable }

// After an error the set may be in any state until restoreModel is called.
func (g *RuleSet) updateModel(model *models.Group) (err error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	defer func() { g.suspendAfter(err) }()
	if err := g.stale.remove(); err != nil {
		return err
	}
	previous := g.Model()
	running := g.Enabled()
	if running && previous.Enable && !g.linked() {
		if err := g.disable(); err != nil {
			return err
		}
	}
	if g.Enabled() && previous.Enable && model.Enable {
		if isDirect(previous.Interface) != isDirect(model.Interface) {
			if err := g.switchModeLocked(model); err != nil {
				return err
			}
			g.restoreState.Store(nil)
			return nil
		}
		// DNS additions use this same lock. Prepare replacement sets without
		// unlinking the existing packet classification or policy routes.
		g.storeModel(model)
		if g.restoreState.Load() != nil || !sameRules(previous.Rules, model.Rules) {
			if err := g.sync(); err != nil {
				g.storeModel(previous)
				return err
			}
		}
		if err := g.ipsetToLink.SetInterface(model.Interface); err != nil {
			g.storeModel(previous)
			return err
		}
		g.restoreState.Store(nil)
		return nil
	}
	if running && previous.Enable != model.Enable {
		if err := g.disable(); err != nil {
			return err
		}
	}
	g.storeModel(model)
	if !running {
		return nil
	}
	return g.enable()
}

// switchModeLocked changes to or from direct routing. Make before break: a
// direct exemption precedes both tiers, so enabling it before unlinking a VPN
// set, or withdrawing it only after a VPN set is linked, moves the traffic in
// one firewall commit, never through other rule sets. After a failure
// restoreModel returns to the previous route.
func (g *RuleSet) switchModeLocked(model *models.Group) error {
	previous := g.Model()
	g.storeModel(model)
	g.setRoute, g.stale = g.newRoute(model.Interface), g.setRoute
	err := g.startRoute()
	if err == nil {
		err = g.stale.remove()
	}
	if err != nil {
		g.storeModel(previous)
	}
	return err
}

// startRoute fills the set before linking it into packet classification.
func (g *RuleSet) startRoute() error {
	if !g.ipsetToLink.Direct() {
		// The other mode owns no chains; clear leftovers of the name.
		if err := g.ipsetToLink.ClearIfDisabled(); err != nil {
			return fmt.Errorf("failed to clear iptables: %w", err)
		}
	}
	if err := g.ipset.Enable(); err != nil {
		return fmt.Errorf("failed to initialize ipset: %w", err)
	}
	if err := g.sync(); err != nil {
		return err
	}
	if err := g.ipsetToLink.Enable(); err != nil {
		return fmt.Errorf("failed to link ipset to interface: %w", err)
	}
	return nil
}

func isDirect(iface string) bool {
	return iface == netfilterTools.Direct
}

func modelFromSpec(spec rulesets.Spec) *models.Group {
	if spec.Model != nil {
		return spec.Model
	}
	return &models.Group{ID: spec.ID, Name: spec.Name, Interface: spec.Interface, Enable: spec.Enable, Rules: spec.Rules}
}

// An edit leaves such a set alone. A renamed one is not, so that a client that
// edits a set waiting for recovery learns whether it works.
func sameSet(a, b *models.Group) bool {
	return a.Name == b.Name && a.Interface == b.Interface && a.Enable == b.Enable && sameRules(a.Rules, b.Rules)
}

// Compare rule values; equivalent request snapshots may have different pointers.
func sameRules(a, b []*models.Rule) bool {
	if len(a) != len(b) {
		return false
	}
	for i, x := range a {
		y := b[i]
		if x.ID != y.ID || x.Type != y.Type || x.Rule != y.Rule || x.Enable != y.Enable {
			return false
		}
	}
	return true
}

func (g *RuleSet) addSubnet(prefix netip.Prefix, ttl netfilterTools.IPSetTimeout) error {
	if g.permanent[prefix] {
		ttl = nil
	}
	return g.ipset.Add(prefix, ttl)
}

// covers reports whether the set routes an address, whichever name led to it. A
// set that waits for recovery may also do so with what is left of it.
func (g *RuleSet) covers(addr netip.Addr) (bool, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.ConfiguredEnabled() && g.restoreState.Load() == nil {
		return false, nil
	}
	for _, ipset := range []*netfilterTools.IPSet{g.ipset, g.stale.ipset} {
		if ipset != nil {
			if found, err := ipset.Contains(addr); found || err != nil {
				return found, err
			}
		}
	}
	if g.filled || !g.ConfiguredEnabled() {
		return false, nil
	}
	// The ipset could not be filled, so its rules have to tell.
	for _, rule := range g.RuleModels() {
		if !rule.IsEnabled() || rule.Type != models.RuleTypeSubnet && rule.Type != models.RuleTypeSubnet6 {
			continue
		}
		for _, prefix := range subnetPrefixes(rule.Rule, rule.Type == models.RuleTypeSubnet6) {
			if prefix.Contains(addr) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (g *RuleSet) enable() error {
	if !g.enabled.CompareAndSwap(false, true) {
		return nil
	}
	g.restoreState.Store(nil) // Only restoreModel records a failure.

	if !g.ConfiguredEnabled() {
		return nil
	}

	g.setRoute = g.newRoute(g.RouteInterface())
	return g.startRoute()
}

// linked reports whether the firewall state includes the rules of the set.
// Caller holds g.locker.
func (g *RuleSet) linked() bool {
	return g.ipsetToLink != nil && g.ipsetToLink.Linked()
}

func (g *RuleSet) Enable() error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if err := g.enable(); err != nil {
		_ = g.disable()
		return err
	}
	return nil
}

func (g *RuleSet) disable() error {
	if !g.Enabled() {
		return nil
	}
	// Start both removals: a set may not stay linked after a failure.
	if err := errors.Join(g.stale.remove(), g.setRoute.remove()); err != nil {
		return err
	}
	g.enabled.Store(false)
	g.restoreState.Store(nil)
	return nil
}

func (g *RuleSet) Disable() error {
	g.locker.Lock()
	defer g.locker.Unlock()
	return g.disable()
}

func (g *RuleSet) sync() error {
	model := g.model.Load()
	return g.syncRules(model.group.Rules, model.domains, false)
}

// entries returns what the rules ask for: their subnets and the known addresses
// of their domains.
func (g *RuleSet) entries(rules []*models.Rule, domains models.DomainIndex) map[netip.Prefix]netfilterTools.IPSetTimeout {
	now := time.Now()
	next := make(map[netip.Prefix]netfilterTools.IPSetTimeout)

	for _, domain := range rules {
		if !domain.IsEnabled() {
			continue
		}
		switch domain.Type {
		case models.RuleTypeSubnet, models.RuleTypeSubnet6:
			for _, prefix := range subnetPrefixes(domain.Rule, domain.Type == models.RuleTypeSubnet6) {
				next[prefix] = nil
			}

		}
	}
	if !domains.Empty() {
		for _, domainName := range g.app.recordsCache.ListKnownDomains() {
			if !domains.Match(domainName) {
				continue
			}
			for _, address := range g.app.recordsCache.GetAddresses(domainName) {
				ttl := remainingTTL(address.Deadline, now)
				if ttl == 0 {
					continue
				}
				addr, ok := netip.AddrFromSlice(address.Address)
				if !ok {
					continue
				}
				host := netip.PrefixFrom(addr, addr.BitLen())
				if oldTTL, exists := next[host]; !exists || (oldTTL != nil && ttl > *oldTTL) {
					next[host] = &ttl
				}
			}
		}
	}

	return next
}

func (g *RuleSet) syncRules(rules []*models.Rule, domains models.DomainIndex, retainOld bool) error {
	next := g.entries(rules, domains)
	g.filled = false
	if retainOld {
		old, err := g.ipset.List()
		if err != nil {
			return err
		}
		retainSubnets(next, old)
	}
	if err := g.ipset.Replace(next); err != nil {
		return fmt.Errorf("failed to replace routing set: %w", err)
	}
	g.published(next)
	return nil
}

// addMissing completes a set that cannot be replaced now. Its blackhole must
// hold all addresses of the group, and the next replacement removes the others.
func (g *RuleSet) addMissing() error {
	model := g.model.Load()
	next := g.entries(model.group.Rules, model.domains)
	for prefix, ttl := range next {
		if err := g.ipset.Add(prefix, ttl); err != nil {
			return err
		}
	}
	g.published(next)
	return nil
}

func (g *RuleSet) published(next map[netip.Prefix]netfilterTools.IPSetTimeout) {
	g.filled = true
	g.permanent = make(map[netip.Prefix]bool)
	for prefix, ttl := range next {
		if ttl == nil && prefix.IsSingleIP() {
			g.permanent[prefix] = true
		}
	}
}

func subnetPrefixes(rule string, ipv6 bool) []netip.Prefix {
	prefix, ok := models.SubnetPrefix(rule, ipv6)
	if !ok {
		return nil
	}
	if prefix.Bits() == 0 {
		// Split /0 until https://github.com/vishvananda/netlink/issues/1091 is resolved.
		upper := prefix.Addr().AsSlice()
		upper[0] = 0x80
		upperAddr, _ := netip.AddrFromSlice(upper)
		return []netip.Prefix{netip.PrefixFrom(prefix.Addr(), 1), netip.PrefixFrom(upperAddr, 1)}
	}
	return []netip.Prefix{prefix}
}

func retainSubnets(next, old map[netip.Prefix]netfilterTools.IPSetTimeout) {
	for subnet, ttl := range old {
		current, exists := next[subnet]
		if !exists || ttl == nil || (current != nil && *ttl > *current) {
			next[subnet] = ttl
		}
	}
}

// Prepare additions for every edited set before any set removes addresses.
// This covers a domain/IP being moved between two existing groups in one edit.
func (g *RuleSet) prepareUpdate(model *models.Group, retainOld bool) (err error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	defer func() { g.suspendAfter(err) }()
	if !g.Enabled() || !g.ConfiguredEnabled() || !model.Enable {
		return nil
	}
	if !g.linked() {
		return nil // Nothing to preserve. updateModel starts the set again.
	}
	if err := g.stale.remove(); err != nil {
		return err
	}
	if isDirect(g.RouteInterface()) != isDirect(model.Interface) {
		if isDirect(model.Interface) {
			return nil // updateModel switches at once.
		}
		// The VPN set must have its addresses before another set gives them up.
		return g.switchModeLocked(model)
	}
	if g.RouteInterface() != model.Interface {
		if err := g.ipsetToLink.SetInterface(netfilterTools.Blackhole); err != nil {
			return err
		}
	}
	if retainOld && !sameRules(g.RuleModels(), model.Rules) {
		return g.syncRules(model.Rules, models.IndexDomains(model), true)
	}
	return nil
}

// keepRouting takes over the details of a model that does not change routing.
func (g *RuleSet) keepRouting(model *models.Group) {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.storeModel(model)
}

// restoreModel returns the set to its model before a failed edit, whatever the
// edit has done to it. A set that cannot be restored now keeps that model, is
// reported as suspended and retried later. For a disabled model this removes
// what is left of the set.
func (g *RuleSet) restoreModel(model *models.Group, running bool) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !running {
		g.storeModel(model)
		return nil
	}
	return g.restoreLocked(model)
}

func (g *RuleSet) restoreLocked(model *models.Group) error {
	pending := g.restoreState.Load()
	err := g.restoreRuntimeLocked(model)
	g.storeModel(model)
	g.restoreState.Store(pending) // Disabling clears it, but the next delay depends on it.
	if err != nil {
		g.recordRestoreFailure(err, time.Now())
	} else {
		g.restoreState.Store(nil)
	}
	return err
}

// restoreRuntimeLocked may be called in any state and repeated after a failure.
// It never removes the link of an enabled set: until the restoration succeeds,
// a VPN set must stay in the desired firewall state, blocked by its blackhole,
// or its known addresses would take the system route.
func (g *RuleSet) restoreRuntimeLocked(model *models.Group) error {
	if !model.Enable {
		if err := errors.Join(g.stale.removeUnwanted(), g.setRoute.removeUnwanted(), g.disable()); err != nil {
			return err
		}
		g.storeModel(model)
		return g.enable()
	}
	g.storeModel(model)
	g.enabled.Store(true)
	hasMode := func(r *setRoute) bool {
		return r.ipset != nil && r.ipsetToLink.Direct() == isDirect(model.Interface)
	}
	if !hasMode(&g.setRoute) && (g.ipset != nil || hasMode(&g.stale)) {
		g.setRoute, g.stale = g.stale, g.setRoute
	}
	if g.ipset == nil {
		g.setRoute = g.newRoute(model.Interface)
	}

	errs := []error{g.stale.removeUnwanted()}
	if err := g.ipset.Enable(); err != nil {
		return errors.Join(append(errs, fmt.Errorf("failed to initialize ipset: %w", err))...)
	}
	linked := g.ipsetToLink.Enabled()
	if linked {
		errs = append(errs, g.ipsetToLink.SetInterface(netfilterTools.Blackhole))
	}
	// Fill the set even if a commit fails: the next one makes use of it. This
	// also removes additions retained during preparation.
	if err := g.sync(); err != nil {
		errs = append(errs, err, g.addMissing())
	}
	if !linked && g.filled {
		errs = append(errs, g.ipsetToLink.EnableSuspended())
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if err := g.ipsetToLink.SetInterface(model.Interface); err != nil {
		return err
	}
	// If nothing had to change here, an earlier commit may still be missing.
	return g.app.nfHelper.Commit()
}

func (g *RuleSet) retryRestore(now time.Time) error {
	state := g.restoreState.Load()
	if state == nil || now.Before(state.next) {
		return nil
	}
	g.locker.Lock()
	defer g.locker.Unlock()
	state = g.restoreState.Load()
	if state == nil || now.Before(state.next) {
		return nil
	}
	if !g.app.enabled.Load() {
		g.restoreState.Store(nil)
		return nil
	}
	return g.restoreLocked(g.Model())
}

// restoreNow does not wait for the next retry. A failure does not delay it.
func (g *RuleSet) restoreNow() error {
	g.locker.Lock()
	defer g.locker.Unlock()
	pending := g.restoreState.Load()
	if pending == nil {
		return nil
	}
	err := g.restoreLocked(g.Model())
	if err != nil {
		g.restoreState.Store(&routingRestoreState{err: fmt.Sprintf("%.512s", err.Error()), delay: pending.delay, next: pending.next})
	}
	return err
}

func (g *RuleSet) refreshRoutes(iface netlink.Link, snapshot *netfilterTools.RouteSnapshot) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.Enabled() || !g.ConfiguredEnabled() || g.restoreState.Load() != nil {
		return nil
	}
	if g.ipsetToLink == nil {
		return fmt.Errorf("routing is not ready")
	}
	return g.ipsetToLink.RefreshRoutes(iface, snapshot)
}
