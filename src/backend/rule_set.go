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

	"github.com/vishvananda/netlink"
)

type RuleSet struct {
	runtimeKey   string
	subscription bool
	model        atomic.Pointer[ruleSetModel]

	enabled atomic.Bool
	locker  sync.Mutex

	app          *App
	ipset        *netfilterTools.IPSet
	ipsetToLink  *netfilterTools.IPSetToLink
	staleLink    *netfilterTools.IPSetToLink // an enabled link of the other mode that must go
	permanent    map[netip.Prefix]bool
	restoreState atomic.Pointer[routingRestoreState]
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
	if err := g.removeStaleLink(); err != nil {
		return err
	}
	previous := g.Model()
	running := g.Enabled()
	if running && previous.Enable && !g.linked() {
		if err := g.disable(); err != nil {
			return err
		}
	}
	// Direct routing has no mark or table to keep, so switching to or from it
	// replaces the routing link instead of changing the interface in place.
	modeChanged := isDirect(previous.Interface) != isDirect(model.Interface)
	if g.Enabled() && previous.Enable && model.Enable && modeChanged {
		if isDirect(model.Interface) {
			if err := g.switchModeLocked(previous, model); err != nil {
				return err
			}
			g.restoreState.Store(nil)
			return nil
		}
		if err := g.leaveDirectLocked(model.Interface); err != nil {
			return err
		}
		previous = g.Model()
	}
	if g.Enabled() && previous.Enable && model.Enable {
		// DNS additions use this same lock. Prepare replacement sets without
		// unlinking the existing packet classification or policy routes.
		g.storeModel(model)
		changed := g.restoreState.Load() != nil || !sameRules(previous.Rules, model.Rules)
		if changed {
			if err := g.sync(); err != nil {
				g.storeModel(previous)
				return err
			}
		}
		if err := g.ipsetToLink.SetInterface(model.Interface); err != nil {
			g.storeModel(previous)
			if changed {
				return errors.Join(err, g.sync())
			}
			return err
		}
		g.restoreState.Store(nil)
		return nil
	}
	if running && (previous.Enable != model.Enable || modeChanged) {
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

// A direct exclusion must never gain new members while changing to VPN.
// First link the existing IPs to the VPN, then let the ordinary update
// replace membership. A set waiting for recovery may lack some of them, so only
// that update clears restoreState. The outer reconciliation also rolls back
// this step.
func (g *RuleSet) leaveDirectLocked(iface string) error {
	previous := g.Model()
	viaVPN := *previous
	viaVPN.Interface = iface
	return g.switchModeLocked(previous, &viaVPN)
}

// Make before break. A direct exemption precedes both tiers, so enabling it
// before unlinking a VPN set, or withdrawing it only after a VPN set is linked,
// moves the traffic in one firewall commit, never through other rule sets.
// The ipset is kept. After a failure restoreModel puts the previous link back.
func (g *RuleSet) switchModeLocked(previous, model *models.Group) error {
	if err := g.removeStaleLink(); err != nil {
		return err
	}
	current := g.ipsetToLink
	next := g.app.nfHelper.IPSetToLink(g.RuntimeKey(), model.Interface, g.ipset, g.subscription)
	g.storeModel(model)
	fail := func(err error) error {
		if next.Enabled() {
			g.staleLink = next
		}
		g.storeModel(previous)
		return err
	}
	if !isDirect(model.Interface) {
		// The current direct link owns no chains; clear leftovers of the name.
		if err := next.ClearIfDisabled(); err != nil {
			return fail(err)
		}
	} else if err := g.sync(); err != nil {
		return fail(err)
	}
	if err := next.Enable(); err != nil {
		return fail(fmt.Errorf("failed to link ipset to interface: %w", err))
	}
	if err := current.Disable(); err != nil {
		return fail(fmt.Errorf("failed to unlink previous routing: %w", err))
	}
	g.ipsetToLink = next
	return nil
}

// removeStaleLink finishes a removal that failed.
func (g *RuleSet) removeStaleLink() error {
	if g.staleLink == nil {
		return nil
	}
	if err := g.staleLink.Disable(); err != nil {
		return fmt.Errorf("failed to remove a stale link: %w", err)
	}
	g.staleLink = nil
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

func (g *RuleSet) contains(addr netip.Addr) (bool, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	if g.ipset == nil {
		return false, nil
	}
	return g.ipset.Contains(addr)
}

func (g *RuleSet) enable() error {
	if !g.enabled.CompareAndSwap(false, true) {
		return nil
	}
	g.restoreState.Store(nil) // Only restoreModel records a failure.

	if !g.ConfiguredEnabled() {
		return nil
	}

	ipset := g.app.nfHelper.IPSet(g.RuntimeKey())
	ipsetToLink := g.app.nfHelper.IPSetToLink(g.RuntimeKey(), g.RouteInterface(), ipset, g.subscription)
	if err := ipsetToLink.ClearIfDisabled(); err != nil {
		return fmt.Errorf("failed to clear iptables: %w", err)
	}

	g.ipset = ipset
	if err := ipset.Enable(); err != nil {
		return fmt.Errorf("failed to initialize ipset: %w", err)
	}

	// Fill the set before linking it into packet classification.
	if err := g.sync(); err != nil {
		return err
	}
	g.ipsetToLink = ipsetToLink
	if err := ipsetToLink.Enable(); err != nil {
		return fmt.Errorf("failed to link ipset to interface: %w", err)
	}

	return nil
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
	err := g.removeStaleLink()
	if g.ipsetToLink != nil {
		if linkErr := g.ipsetToLink.Disable(); linkErr != nil {
			err = errors.Join(err, fmt.Errorf("failed to unlink ipset from interface: %w", linkErr))
		} else {
			g.ipsetToLink = nil
		}
	}
	if err != nil {
		return err
	}
	if g.ipset != nil {
		if err := g.ipset.Disable(); err != nil {
			return fmt.Errorf("failed to destroy ipset: %w", err)
		}
		g.ipset = nil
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

func (g *RuleSet) syncRules(rules []*models.Rule, domains models.DomainIndex, retainOld bool) error {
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
	g.permanent = make(map[netip.Prefix]bool)
	for prefix, ttl := range next {
		if ttl == nil && prefix.IsSingleIP() {
			g.permanent[prefix] = true
		}
	}
	return nil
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
	if err := g.removeStaleLink(); err != nil {
		return err
	}
	if isDirect(g.RouteInterface()) && !isDirect(model.Interface) {
		// In a multi-list move even the preparation can add new addresses.
		if err := g.leaveDirectLocked(model.Interface); err != nil {
			return err
		}
	} else if g.RouteInterface() != model.Interface {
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
	// A link that failed to start has nothing to restore.
	for _, link := range []**netfilterTools.IPSetToLink{&g.ipsetToLink, &g.staleLink} {
		if *link != nil && !(*link).Enabled() {
			*link = nil
		}
	}
	if !model.Enable || g.ipsetToLink == nil && g.staleLink == nil {
		if err := g.disable(); err != nil {
			return err
		}
	}
	g.storeModel(model)
	if !model.Enable {
		return g.enable()
	}
	nh := g.app.nfHelper
	if !g.Enabled() {
		g.enabled.Store(true)
		g.ipset = nh.IPSet(g.RuntimeKey())
		if err := g.ipset.Enable(); err != nil {
			return errors.Join(fmt.Errorf("failed to initialize ipset: %w", err), g.disable())
		}
	}
	direct := isDirect(model.Interface)
	if g.ipsetToLink != nil && g.ipsetToLink.Direct() != direct || g.staleLink != nil && g.staleLink.Direct() == direct {
		g.ipsetToLink, g.staleLink = g.staleLink, g.ipsetToLink
	}

	var err error
	if g.ipsetToLink != nil {
		err = g.ipsetToLink.SetInterface(netfilterTools.Blackhole)
	} else {
		g.ipsetToLink = nh.IPSetToLink(g.RuntimeKey(), model.Interface, g.ipset, g.subscription)
		err = g.ipsetToLink.EnableSuspended()
	}
	if !direct {
		// The exemption must be gone before the set gains members.
		if staleErr := g.removeStaleLink(); staleErr != nil {
			return errors.Join(err, staleErr)
		}
	}
	// Fill the set even if a commit failed. The next one makes use of it. This
	// also removes additions retained during preparation.
	if err = errors.Join(err, g.sync()); err != nil {
		return err
	}
	if err := g.ipsetToLink.SetInterface(model.Interface); err != nil {
		return err
	}
	if err := g.removeStaleLink(); err != nil {
		return err
	}
	// If nothing had to change here, an earlier commit may still be missing.
	return nh.Commit()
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
