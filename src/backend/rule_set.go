package magitrickle

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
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

	// Until an edit ends, the routes keep their former ipsets, so that a rollback
	// needs no additions.
	edited bool
}

// setRoute is the ipset of a rule set and its link to the firewall. Direct and
// VPN routing use different ones: a change of mode prepares the new route and
// only then removes the old one, so neither gets the addresses of the other.
type setRoute struct {
	ipset       *netfilterTools.IPSet
	ipsetToLink *netfilterTools.IPSetToLink
	permanent   map[netip.Prefix]bool
	content     *models.Group // the ipset has got everything that its rules ask for
	lacking     bool          // but maybe not all that DNS has brought since then
	extra       bool          // it also has other addresses
	exact       bool          // its entries are the very ones of the rules; others may route the same

	former   []formerContent // what it had before, oldest first
	retained int             // so many are left from an edit that could not be undone
}

type formerContent struct {
	*netfilterTools.FormerIPSet
	reduced bool // the next content lacks some of it
}

func (r *setRoute) filled(model *models.Group) bool {
	return r.content != nil && sameRules(r.content.Rules, model.Rules)
}

// block holds the traffic of a VPN route, so that other sets may change first.
func (r *setRoute) block() error {
	if r.ipsetToLink == nil || r.ipsetToLink.Direct() || !r.ipsetToLink.Linked() {
		return nil
	}
	return r.ipsetToLink.SetInterface(netfilterTools.Blackhole)
}

func (g *RuleSet) newRoute(iface string) setRoute {
	name := g.RuntimeKey()
	if isDirect(iface) {
		name += "_d"
	}
	ipset := g.app.nfHelper.IPSet(name)
	return setRoute{ipset: ipset, ipsetToLink: g.app.nfHelper.IPSetToLink(g.RuntimeKey(), iface, ipset, g.subscription)}
}

// unlink may be repeated after a failure.
func (r *setRoute) unlink() error {
	if r.ipsetToLink != nil {
		if err := r.ipsetToLink.Disable(); err != nil {
			return fmt.Errorf("failed to unlink ipset from interface: %w", err)
		}
	}
	return nil
}

// remove also destroys the ipset, which stays as long as a rule may refer to it.
func (r *setRoute) remove() error {
	if err := r.unlink(); err != nil {
		return err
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

// has reports whether the set needs no other addresses for a model. A healthy set
// goes on without an address that the kernel has refused, because DNS does not
// return it. A blackhole must have it: clients may know it by another name. A set
// that waits for recovery is not restored without it either.
func (g *RuleSet) has(model *models.Group) bool {
	return g.filled(model) && (!g.lacking || g.restoreState.Load() == nil && model.Interface != netfilterTools.Blackhole)
}

func newRuleSetModel(group *models.Group) *ruleSetModel {
	return &ruleSetModel{group: group, domains: models.IndexDomains(group)}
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
	if g.filled(group) {
		g.content = group // Do not keep a second copy of equal rules.
	}
	g.model.Store(newRuleSetModel(group))
}

func (g *RuleSet) IDValue() intID.ID          { return g.Model().ID }
func (g *RuleSet) RuntimeKey() string         { return g.runtimeKey }
func (g *RuleSet) DisplayName() string        { return g.Model().Name }
func (g *RuleSet) RouteInterface() string     { return g.Model().Interface }
func (g *RuleSet) RuleModels() []*models.Rule { return g.Model().Rules }
func (g *RuleSet) ConfiguredEnabled() bool    { return g.Model().Enable }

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
	if len(a) == 0 || &a[0] == &b[0] {
		return true // Published rules are immutable.
	}
	for i, x := range a {
		y := b[i]
		if x.ID != y.ID || x.Type != y.Type || x.Rule != y.Rule || x.Enable != y.Enable {
			return false
		}
	}
	return true
}

func (g *RuleSet) addSubnet(prefix netip.Prefix, until time.Time) error {
	if g.permanent[prefix] {
		until = time.Time{}
	}
	return g.ipset.Add(prefix, until)
}

// covers reports whether the set routes an address, whichever name led to it. A
// set that waits for recovery may also do so with what is left of it, and its
// rules decide about the addresses that it lacks.
func (g *RuleSet) covers(addr netip.Addr) (bool, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	state := g.restoreState.Load()
	if !g.ConfiguredEnabled() && state == nil {
		return false, nil
	}
	for _, ipset := range []*netfilterTools.IPSet{g.ipset, g.stale.ipset} {
		if ipset != nil {
			if found, err := ipset.Contains(addr); found || err != nil {
				return found, err
			}
		}
	}
	return g.ConfiguredEnabled() && state != nil && g.wanted(state).contain(addr), nil
}

// wanted returns what the rules of a set that waits for recovery ask for. Each
// failed attempt to restore it starts a new index, which has no expired
// addresses. Caller holds g.locker.
func (g *RuleSet) wanted(state *routingRestoreState) *wantedAddresses {
	if model := g.model.Load(); state.wanted == nil || state.wanted.model != model {
		state.wanted = newWantedAddresses(model, g.entries(model))
	}
	return state.wanted
}

// contains looks into the kernel, whatever state the set is in.
func (g *RuleSet) contains(addr netip.Addr) (bool, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	if g.ipset == nil {
		return false, nil
	}
	return g.ipset.Contains(addr)
}

// linked reports whether the firewall state includes the rules of the set.
// Caller holds g.locker.
func (g *RuleSet) linked() bool {
	return g.ipsetToLink != nil && g.ipsetToLink.Linked()
}

func (g *RuleSet) Enable() error {
	if g.Enabled() {
		return nil
	}
	err := g.prepare(g.Model(), false, false, false)
	if err != nil {
		_ = g.Disable()
	}
	return err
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

// entries returns what the rules of a model ask for: their subnets and the known
// addresses of their domains. Families without iptables are left out, because the
// kernel never has them.
func (g *RuleSet) entries(model *ruleSetModel) addresses {
	rules, domains := model.group.Rules, model.domains
	next := make(addresses)

	for _, domain := range rules {
		if !domain.IsEnabled() {
			continue
		}
		switch domain.Type {
		case models.RuleTypeSubnet, models.RuleTypeSubnet6:
			for _, prefix := range subnetPrefixes(domain.Rule, domain.Type == models.RuleTypeSubnet6) {
				next[prefix] = time.Time{}
			}

		}
	}
	if !domains.Empty() {
		for _, domainName := range g.app.recordsCache.ListKnownDomains() {
			if !domains.Match(domainName) {
				continue
			}
			for _, address := range g.app.recordsCache.GetAddresses(domainName) {
				if addr, ok := netip.AddrFromSlice(address.Address); ok {
					next.extend(netip.PrefixFrom(addr, addr.BitLen()), address.Deadline)
				}
			}
		}
	}

	if nh := g.app.nfHelper; nh != nil {
		maps.DeleteFunc(next, func(p netip.Prefix, _ time.Time) bool { return !nh.Handles(p) })
	}
	return next
}

// sync fills the ipset with what the rules ask for, and with keepOld also with
// everything that it already has. During an edit it keeps the former content. The
// ipset gets the very entries of the rules, because others take memory even if they
// route the same addresses. If the kernel refuses that, the same addresses are enough
// until the next edit.
func (g *RuleSet) sync(keepOld, restoring bool) error {
	present, unread := g.ipset.List()
	if unread != nil && keepOld {
		return unread
	}
	old, wanted := addresses(present), g.entries(g.model.Load())
	exact, extra, next := unread == nil && old.equal(wanted), false, wanted
	if keepOld && !exact {
		extra = !wanted.include(old)
		next = maps.Clone(wanted)
		next.extendAll(old)
	}
	if exact || keepOld && old.include(wanted) {
		g.published(next, extra, exact)
		return nil
	}
	former, intact, err := g.ipset.Replace(next, g.edited && !restoring)
	if former != nil {
		g.former = append(g.former, formerContent{former, !keepOld})
	}
	if err == nil {
		g.published(next, extra, !keepOld || next.equal(wanted))
		return nil
	}
	if intact && unread == nil && old.include(wanted) && wanted.include(old) {
		log.Warn().Err(err).Str("id", g.IDValue().String()).Msg("the ipset keeps entries that are not needed")
		g.published(next, false, false)
		return nil
	}
	if !intact {
		g.content = nil
	}
	return fmt.Errorf("failed to replace routing set: %w", err)
}

// recall brings back what the ipset had before the edit if it lacks something of
// that. The kernel may refuse to fill it. As long as other sets may need what the
// edit has added, the set keeps it too, so recall takes the latest former content.
// The caller checks with sync what the set has now.
func (g *RuleSet) recall() error {
	n := len(g.former) - 1
	if n < 0 {
		return nil
	}
	last := g.former[n]
	var present, had addresses
	present, err := g.ipset.List()
	had, unread := g.ipset.ListFormer(last.FormerIPSet)
	wanted := g.entries(g.model.Load())
	if err = errors.Join(err, unread); err == nil {
		useful, inPresent, inFormer := false, present.keeper(), had.keeper()
		for prefix, until := range wanted {
			useful = useful || !inPresent(prefix, until) && inFormer(prefix, until)
		}
		if !useful {
			return nil
		}
		err = g.completeFormer(last, had, wanted)
	} else if !last.reduced {
		return err
	}
	g.content = nil // The former content may be that of other rules.
	if recalled := g.ipset.Recall(last.FormerIPSet); recalled != nil {
		return errors.Join(err, recalled)
	}
	g.former = slices.Delete(g.former, n, n+1)
	return err
}

// recallExact ends a rollback: the ipset gets rid of what the edit has added.
func (g *RuleSet) recallExact() bool {
	if len(g.former) == 0 {
		return false
	}
	first := g.former[0]
	had, err := g.ipset.ListFormer(first.FormerIPSet)
	wanted := g.entries(g.model.Load())
	if err != nil || !wanted.include(had) || g.completeFormer(first, had, wanted) != nil || g.ipset.Recall(first.FormerIPSet) != nil {
		return false
	}
	g.former = slices.Delete(g.former, 0, 1)
	g.published(wanted, false, wanted.equal(had))
	return true
}

// releaseFormer gives up what the ipset had before an edit when that has ended. A
// set that waits for recovery keeps it until it has everything again: the kernel
// may still refuse to fill it. A later edit that fails too has nothing to add.
func (g *RuleSet) releaseFormer() {
	if g.edited {
		return
	}
	model, keep := g.Model(), 0
	if g.restoreState.Load() != nil && model.Enable && (g.extra || !g.filled(model)) {
		if keep = len(g.former); g.retained != 0 {
			keep = min(keep, g.retained)
		}
	}
	g.setRoute.discardFormer(keep)
	g.stale.discardFormer(0)
}

func (r *setRoute) discardFormer(from int) {
	for _, former := range r.former[from:] {
		r.ipset.Discard(former.FormerIPSet)
	}
	r.former, r.retained = slices.Delete(r.former, from, len(r.former)), from
}

// completeFormer adds the addresses that DNS has brought during the edit. Their
// answers wait until it has ended.
func (g *RuleSet) completeFormer(former formerContent, had, wanted addresses) error {
	keep := had.keeper()
	for prefix, until := range wanted {
		if !keep(prefix, until) {
			if err := g.ipset.AddFormer(former.FormerIPSet, prefix, until); err != nil {
				return err
			}
		}
	}
	return nil
}

// addMissing completes a set that cannot be replaced now. The next replacement
// removes the other addresses.
func (g *RuleSet) addMissing() error {
	next := g.entries(g.model.Load())
	if g.lacking = true; !g.filled(g.Model()) {
		g.content = nil // A failure may leave some of the additions.
	}
	for prefix, until := range next {
		if err := g.addSubnet(prefix, until); err != nil {
			return err
		}
	}
	g.published(next, true, false)
	return nil
}

func (g *RuleSet) published(next addresses, extra, exact bool) {
	g.content, g.lacking, g.extra, g.exact = g.Model(), false, extra, exact
	g.permanent = make(map[netip.Prefix]bool)
	for prefix, until := range next {
		if until.IsZero() && prefix.IsSingleIP() {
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
		lower, upper := halves(prefix)
		return []netip.Prefix{lower, upper}
	}
	return []netip.Prefix{prefix}
}

// prepare gives the set everything that the model needs. It takes nothing away
// that may still be in use, neither addresses nor a route of the other mode:
// finish does that after all sets are prepared. Both work from any state that a
// failed attempt has left. keepOld tells that other sets change too, block that
// the traffic of a set with other rules must be held until finish. While an edit
// is undone, a failure does not end the preparation.
func (g *RuleSet) prepare(model *models.Group, keepOld, block, restoring bool) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.storeModel(model)
	g.enabled.Store(true)

	if !model.Enable {
		if block {
			return errors.Join(g.setRoute.block(), g.stale.block())
		}
		return nil
	}
	direct := isDirect(model.Interface)
	hasMode := func(r *setRoute) bool { return r.ipset != nil && r.ipsetToLink.Direct() == direct }
	if !hasMode(&g.setRoute) && (g.ipset != nil || hasMode(&g.stale)) {
		g.setRoute, g.stale = g.stale, g.setRoute
	}
	if g.ipset == nil {
		g.setRoute = g.newRoute(model.Interface)
	}
	if err := g.ipset.Enable(); err != nil {
		return fmt.Errorf("failed to initialize ipset: %w", err)
	}
	var errs []error
	if block {
		errs = append(errs, g.stale.block())
	}

	link, iface := g.ipsetToLink, model.Interface
	used := link.Enabled()
	if direct {
		// Without an exemption the set routes nothing and may lose addresses.
		used = link.Linked() && link.Interface() == netfilterTools.Direct
	} else if !used {
		// The other mode owns no chains; clear leftovers of the name.
		if err := link.ClearIfDisabled(); err != nil {
			errs = append(errs, fmt.Errorf("failed to clear iptables: %w", err))
		}
		if block {
			iface = netfilterTools.Blackhole
		}
	} else if link.Interface() != iface || block && (g.extra || !g.has(model)) {
		iface = netfilterTools.Blackhole // Additions must not use the old interface.
		if err := link.SetInterface(iface); err != nil {
			errs = append(errs, err)
			if link.Interface() != iface {
				return errors.Join(errs...)
			}
		}
	}
	if restoring && !g.has(model) {
		if err := g.recall(); err != nil {
			log.Warn().Err(err).Str("id", g.IDValue().String()).Msg("the former addresses were not restored at once")
		}
	}
	// A route that is not in use may lose addresses at once, and must do so
	// before it is linked: an exemption would let them pass.
	if !g.has(model) && keepOld || !used && (g.extra || !g.has(model)) {
		if err := g.sync(used, restoring); err != nil {
			errs = append(errs, err)
			if !restoring || direct && !used {
				return errors.Join(errs...) // The set still has what it had.
			}
			if err := g.addMissing(); err != nil {
				errs = append(errs, err)
			}
			if !used && (g.extra || !g.filled(model)) {
				iface = netfilterTools.Blackhole // It may have addresses of another VPN.
			}
		}
	}
	// Even if something has failed: a later commit makes use of the link, and a VPN
	// route holds at least what it has.
	if err := link.Link(iface); err != nil {
		errs = append(errs, fmt.Errorf("failed to link ipset to interface: %w", err))
	}
	return errors.Join(errs...)
}

// mustWait reports whether finish would take addresses from VPN routes of the
// set, or the set is not even prepared. If it has addresses that another set
// lacks, finish must not release its traffic either.
func (g *RuleSet) mustWait(exposed bool) bool {
	g.locker.Lock()
	defer g.locker.Unlock()
	vpn := func(r *setRoute) bool { return r.ipset != nil && !r.ipsetToLink.Direct() }
	return vpn(&g.stale) || vpn(&g.setRoute) && (!g.ConfiguredEnabled() || g.extra || !g.linked() || !g.has(g.Model()) ||
		exposed && g.ipsetToLink.Interface() != g.RouteInterface())
}

// finish takes away what the model does not need from the routes of one mode.
// When it succeeds for both, the set works according to its model. The ipset of a
// route that an edit removes stays for a rollback. While an edit is undone, a
// route that must go does nothing even if it cannot be removed: it is emptied.
func (g *RuleSet) finish(direct, restoring bool) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	model := g.Model()
	routes := []*setRoute{&g.stale}
	if !model.Enable {
		routes = append(routes, &g.setRoute)
	}
	var errs []error
	for _, r := range routes {
		if r.ipset == nil || r.ipsetToLink.Direct() != direct {
			continue
		}
		if !restoring {
			errs = append(errs, r.unlink())
			continue
		}
		r.content = nil
		errs = append(errs, r.ipset.Flush(), r.remove())
	}
	if err := errors.Join(errs...); err != nil || !model.Enable || isDirect(model.Interface) != direct {
		return err
	}
	if g.ipset == nil {
		return errors.New("routing is not prepared")
	}
	link := g.ipsetToLink
	if iface := link.Interface(); !direct && iface != model.Interface && iface != netfilterTools.Blackhole {
		if err := g.block(); err != nil {
			return err // Not prepared.
		}
	}
	if (g.extra || !g.exact || !g.has(model) || g.restoreState.Load() != nil) && !(restoring && g.recallExact()) {
		if err := g.sync(false, restoring); err != nil {
			return err
		}
	}
	return link.Link(model.Interface)
}

// beginEdit makes the set keep what it has for a rollback until endEdit.
func (g *RuleSet) beginEdit() {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.edited = true
}

func (g *RuleSet) endEdit() {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.edited = false
	g.releaseFormer()
	for _, r := range []*setRoute{&g.setRoute, &g.stale} {
		if r.ipset != nil && !r.ipsetToLink.Enabled() && (r == &g.stale || !g.ConfiguredEnabled()) {
			_ = r.remove() // Nothing refers to it any more.
		}
	}
}

// keepRouting takes over the details of a model that does not change routing.
func (g *RuleSet) keepRouting(model *models.Group) {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.storeModel(model)
}

// hold stops the routes of one mode from serving more than the model asks for
// while the set cannot be restored: another set may have to route those
// addresses. A VPN route becomes a blackhole. An exemption is withdrawn, so that
// other sets decide. The first result tells whether nothing is served any more.
func (g *RuleSet) hold(direct bool) (bool, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	return g.holdLocked(direct)
}

func (g *RuleSet) holdLocked(direct bool) (held bool, err error) {
	model := g.Model()
	held = true
	for _, r := range []*setRoute{&g.setRoute, &g.stale} {
		link := r.ipsetToLink
		if link == nil || link.Direct() != direct || !link.Enabled() {
			continue
		}
		own := r == &g.setRoute && model.Enable
		if own && !r.extra && r.filled(model) && link.Interface() == model.Interface {
			continue
		}
		if link.Linked() {
			err = errors.Join(err, link.SetInterface(netfilterTools.Blackhole))
			if link.Interface() == netfilterTools.Blackhole {
				continue
			}
		}
		// The rules stay, so nothing may match them. The addresses of a VPN set
		// that is needed must not go to WAN instead.
		if direct || !own && !link.Linked() {
			r.content = nil
			failure := r.ipset.Flush()
			if failure == nil {
				continue
			}
			err = errors.Join(err, failure)
		}
		held = false
	}
	return held, err
}

// suspend records that the set could not be restored, and holds what it must not
// serve. An attempt before the time of the next retry does not delay it. The
// result joins err with what has failed here.
func (g *RuleSet) suspend(err error, now time.Time) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	for _, direct := range []bool{false, true} {
		_, failure := g.holdLocked(direct)
		err = errors.Join(err, failure)
	}
	previous := g.restoreState.Load()
	g.recordRestoreFailure(err, now)
	if previous != nil && now.Before(previous.next) {
		state := *g.restoreState.Load()
		state.delay, state.next = previous.delay, previous.next
		g.restoreState.Store(&state)
	}
	g.releaseFormer()
	return err
}

func (g *RuleSet) restored() {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.restoreState.Store(nil)
	g.releaseFormer()
}

func (g *RuleSet) refreshRoutes(iface netlink.Link, snapshot *netfilterTools.RouteSnapshot) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.Enabled() || !g.ConfiguredEnabled() {
		return nil
	}
	if g.restoreState.Load() != nil && (!g.linked() || g.ipsetToLink.Interface() != g.RouteInterface()) {
		return nil // The restoration adds the routes.
	}
	if g.ipsetToLink == nil {
		return fmt.Errorf("routing is not ready")
	}
	return g.ipsetToLink.RefreshRoutes(iface, snapshot)
}
