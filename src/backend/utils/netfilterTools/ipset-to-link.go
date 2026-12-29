package netfilterTools

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"sync/atomic"

	"magitrickle/utils/iptables"

	"github.com/rs/zerolog/log"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const Blackhole = "blackhole"

// maxMark is the last number for a mark and its routing table.
const maxMark = 0x7ffffffe

// Direct is the interface value of a rule set whose traffic bypasses
// WeirdTrickle: it is exempted before both tiers and keeps the router's own
// marks and routes, with no mark, table, filter or NAT rules of its own.
const Direct = "direct"

type IPSetToLink struct {
	enabled atomic.Bool
	locker  sync.Mutex

	// The link has started, but its rules are not in the desired firewall state:
	// not yet, or not any more because a removal has not finished. It is neither
	// usable nor gone: Disable continues the removal, SetInterface restores it.
	unstaged bool

	// The routes and rules for ifaceName are not all in place, so setting the
	// same interface again must repeat the change.
	incomplete bool

	direct       bool // fixed at creation; changing mode recreates the link
	chainName    string
	routingChain string
	ifaceName    string
	startIdx     uint32
	ipset        *IPSet
	nh           *Helper
	mark         uint32
	table        int
	ip4Rule      *netlink.Rule
	ip6Rule      *netlink.Rule
	ip4Route     [2]*netlink.Route
	ip6Route     [2]*netlink.Route
}

func (r *IPSetToLink) ipsetName(ipt *iptables.IPTables) string {
	if ipt.Proto() == iptables.ProtocolIPv4 {
		return r.ipset.ipsetName + "_4"
	}
	return r.ipset.ipsetName + "_6"
}

// stageRules adds everything the link owns to the desired firewall state.
func (r *IPSetToLink) stageRules(ipt *iptables.IPTables) error {
	if err := r.stageInterface(ipt); err != nil {
		return err
	}
	if err := ipt.Append("filter", "FORWARD", "-j", r.chainName); err != nil {
		return fmt.Errorf("failed to link the filter chain: %w", err)
	}

	if err := ipt.RegisterChainOverride("mangle", r.chainName); err != nil {
		return fmt.Errorf("failed to create the mangle chain: %w", err)
	}
	// The tier checks membership before entering this chain, so MARK and
	// CONNMARK share one lookup. Fall through to preserve last-match priority.
	for _, rule := range [][]string{
		{"-j", "MARK", "--set-mark", strconv.Itoa(int(r.mark))},
		{"-j", "CONNMARK", "--save-mark"}, // Required for Keenetic routing; keep saving on every match.
	} {
		if err := ipt.Append("mangle", r.chainName, rule...); err != nil {
			return fmt.Errorf("failed to append a mark rule: %w", err)
		}
	}
	// Last in its tier. SetRoutingOrder restores the configured position.
	jump := []string{"-m", "set", "--match-set", r.ipsetName(ipt), "dst", "-j", r.chainName}
	if err := errors.Join(ipt.Delete("mangle", r.routingChain, jump...), ipt.Append("mangle", r.routingChain, jump...)); err != nil {
		return fmt.Errorf("failed to link the mangle chain: %w", err)
	}

	if err := ipt.RegisterChainOverride("nat", r.chainName); err != nil {
		return fmt.Errorf("failed to create the nat chain: %w", err)
	}
	if err := ipt.Append("nat", r.chainName, "-m", "set", "--match-set", r.ipsetName(ipt), "dst", "-j", "MASQUERADE"); err != nil {
		return fmt.Errorf("failed to append the NAT rule: %w", err)
	}
	if err := ipt.Append("nat", "POSTROUTING", "-j", r.chainName); err != nil {
		return fmt.Errorf("failed to link the nat chain: %w", err)
	}
	return nil
}

// stageInterface stages only the rules that depend on the interface.
func (r *IPSetToLink) stageInterface(ipt *iptables.IPTables) error {
	if err := ipt.RegisterChainOverride("filter", r.chainName); err != nil {
		return fmt.Errorf("failed to create the filter chain: %w", err)
	}
	if r.ifaceName != Blackhole {
		if err := ipt.Append("filter", r.chainName, "-o", r.ifaceName, "-m", "set", "--match-set", r.ipsetName(ipt), "dst", "-j", "ACCEPT"); err != nil {
			return fmt.Errorf("failed to allow forwarding: %w", err)
		}
	}
	if err := r.nh.guardLink(ipt, r.ipset.ipsetName, guardedLink{r.ifaceName, r.mark}); err != nil {
		return fmt.Errorf("failed to guard egress: %w", err)
	}
	return nil
}

func (r *IPSetToLink) stageRemoval(ipt *iptables.IPTables) error {
	return errors.Join(
		ipt.RegisterChainDelete("filter", r.chainName),
		ipt.Delete("filter", "FORWARD", "-j", r.chainName),
		ipt.RegisterChainDelete("mangle", r.chainName),
		ipt.Delete("mangle", r.routingChain, "-m", "set", "--match-set", r.ipsetName(ipt), "dst", "-j", r.chainName),
		ipt.RegisterChainDelete("nat", r.chainName),
		ipt.Delete("nat", "POSTROUTING", "-j", r.chainName),
		r.nh.unguardLink(ipt, r.ipset.ipsetName),
	)
}

func (r *IPSetToLink) insertIPRule() error {
	if r.nh.IPTables4 != nil && r.ip4Rule == nil {
		rule := netlink.NewRule()
		rule.Mark = r.mark
		rule.Table = r.table
		rule.Family = nl.FAMILY_V4
		_ = netlink.RuleDel(rule)
		err := netlink.RuleAdd(rule)
		if err != nil {
			return fmt.Errorf("error while mapping marked packages to table: %w", err)
		}
		r.ip4Rule = rule
	}

	if r.nh.IPTables6 != nil && r.ip6Rule == nil {
		rule := netlink.NewRule()
		rule.Mark = r.mark
		rule.Table = r.table
		rule.Family = nl.FAMILY_V6
		_ = netlink.RuleDel(rule)
		err := netlink.RuleAdd(rule)
		if err != nil {
			return fmt.Errorf("error while mapping marked packages to table: %w", err)
		}
		r.ip6Rule = rule
	}

	return nil
}

func (r *IPSetToLink) deleteIPRule() error {
	var errs []error

	if r.ip4Rule != nil {
		err := netlink.RuleDel(r.ip4Rule)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("error while deleting rule: %w", err))
		} else {
			r.ip4Rule = nil
		}
	}

	if r.ip6Rule != nil {
		err := netlink.RuleDel(r.ip6Rule)
		if err != nil && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("error while deleting rule: %w", err))
		} else {
			r.ip6Rule = nil
		}
	}

	return errors.Join(errs...)
}

func (r *IPSetToLink) insertIPRoute() error {
	var iface netlink.Link
	if r.ifaceName != Blackhole {
		var err error
		iface, err = netlink.LinkByName(r.ifaceName)
		if err != nil && !errors.As(err, &netlink.LinkNotFoundError{}) {
			return fmt.Errorf("error while getting interface: %w", err)
		}
	}
	return r.ensureRoutes(iface, nil)
}

func (r *IPSetToLink) ensureRoutes(iface netlink.Link, snapshot *RouteSnapshot) error {
	var errs []error
	for _, f := range []struct {
		enabled      bool
		family, size int
		routes       *[2]*netlink.Route
	}{
		{r.nh.IPTables4 != nil, nl.FAMILY_V4, net.IPv4len, &r.ip4Route},
		{r.nh.IPTables6 != nil, nl.FAMILY_V6, net.IPv6len, &r.ip6Route},
	} {
		if !f.enabled {
			continue
		}
		var defaults []netlink.Route
		if snapshot != nil {
			defaults = snapshot.tables[routeKey{f.family, r.table}]
		}
		if !hasOwnBlackholeRoute(defaults) {
			fallback := &netlink.Route{
				Priority: blackholeRouteMetric,
				Dst:      &net.IPNet{IP: make(net.IP, f.size), Mask: make(net.IPMask, f.size)},
				Table:    r.table,
				Type:     unix.RTN_BLACKHOLE,
				Family:   f.family,
			}
			if err := netlink.RouteAdd(fallback); err != nil && !errors.Is(err, unix.EEXIST) {
				errs = append(errs, fmt.Errorf("adding blackhole route for family %d: %w", f.family, err))
				continue
			}
			f.routes[0] = fallback
		}
		if iface == nil || iface.Attrs().Flags&net.FlagUp == 0 {
			continue
		}
		var err error
		f.routes[1], err = r.updateIfaceRoute(iface, f.family, f.routes[1], snapshot)
		if err != nil && r.nh.Starting {
			// The gateway may be unreachable for now. The blackhole route holds
			// this traffic, and the network checks add the route later.
			log.Warn().Str("iface", r.ifaceName).Err(err).Int("family", f.family).Msg("starting without a route to the interface")
			err = nil
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (r *IPSetToLink) updateIfaceRoute(iface netlink.Link, family int, current *netlink.Route, snapshot *RouteSnapshot) (*netlink.Route, error) {
	ipLen := net.IPv4len
	if family == nl.FAMILY_V6 {
		ipLen = net.IPv6len
	}

	route := &netlink.Route{
		Priority:  deviceRouteMetric,
		LinkIndex: iface.Attrs().Index,
		Table:     r.table,
		Family:    family,
		Dst:       &net.IPNet{IP: make(net.IP, ipLen), Mask: make(net.IPMask, ipLen)},
	}

	if iface.Attrs().Flags&net.FlagPointToPoint == 0 {
		if snapshot != nil {
			route.Gw = defaultGateway(snapshot.main[routeKey{family, route.LinkIndex}])
		} else {
			gateway, err := getGwFromIface(iface, family)
			if err != nil {
				log.Warn().Str("iface", r.ifaceName).Err(err).Int("family", family).Msg("gateway not found")
			} else {
				route.Gw = gateway
			}
		}
	}
	if snapshot != nil && snapshot.contains(route) {
		// If the device was recreated independently, remember its current
		// index for cleanup even when no kernel write was needed.
		if current == nil || current.LinkIndex != route.LinkIndex || !current.Gw.Equal(route.Gw) {
			return route, nil
		}
		return current, nil
	}

	// An unchanged gateway does not imply the route still exists: link/address
	// changes can remove it, and a recreated interface gets a new index.
	if err := netlink.RouteReplace(route); err != nil {
		// EACCES: IPv6 is disabled on this interface (Linux 4.17 and newer).
		if errors.Is(err, unix.ENODEV) || family == nl.FAMILY_V6 && errors.Is(err, unix.EACCES) {
			log.Warn().Str("iface", r.ifaceName).Int("family", family).Msg("interface not ready for this IP family, skipping route")
			return current, nil
		}
		return current, fmt.Errorf("error replacing iface route: %w", err)
	}
	return route, nil
}

func getGwFromIface(iface netlink.Link, family int) (net.IP, error) {
	routes, err := netlink.RouteListFiltered(family, &netlink.Route{
		LinkIndex: iface.Attrs().Index,
	}, netlink.RT_FILTER_OIF)
	if err != nil {
		return nil, err
	}
	if gateway := defaultGateway(routes); gateway != nil {
		return gateway, nil
	}
	return nil, fmt.Errorf("no gateway found for interface %s", iface.Attrs().Name)
}

func defaultGateway(routes []netlink.Route) net.IP {
	var best *netlink.Route
	for i := range routes {
		route := &routes[i]
		if route.Gw == nil {
			continue
		}
		if route.Dst != nil {
			if ones, _ := route.Dst.Mask.Size(); ones != 0 {
				continue
			}
		}
		if best == nil || route.Priority < best.Priority {
			best = route
		}
	}
	if best != nil {
		return best.Gw
	}
	return nil
}

func (r *IPSetToLink) deleteIPRoute() error {
	errs := make([]error, 0)

	for i := 1; i >= 0; i-- {
		if r.ip4Route[i] == nil {
			continue
		}
		err := netlink.RouteDel(r.ip4Route[i])
		if err != nil && !errors.Is(err, unix.ESRCH) {
			errs = append(errs, fmt.Errorf("error while deleting route: %w", err))
			continue
		}
		r.ip4Route[i] = nil
	}

	for i := 1; i >= 0; i-- {
		if r.ip6Route[i] == nil {
			continue
		}
		err := netlink.RouteDel(r.ip6Route[i])
		if err != nil && !errors.Is(err, unix.ESRCH) {
			errs = append(errs, fmt.Errorf("error while deleting route: %w", err))
			continue
		}
		r.ip6Route[i] = nil
	}

	return errors.Join(errs...)
}

// reserveMarkAndTable finds a free number and keeps it until the link is
// disabled. The kernel alone does not show every number in use: a link may own
// one without a rule or route yet, or the firmware may have removed them.
func (r *IPSetToLink) reserveMarkAndTable() (idx uint32, err error) {
	// Find unused mark and table
	markMap := make(map[uint32]struct{})
	tableMap := map[int]struct{}{0: {}, 253: {}, 254: {}, 255: {}}

	rules, err := netlink.RuleList(nl.FAMILY_ALL)
	if err != nil {
		return 0, fmt.Errorf("error while getting rules: %w", err)
	}
	for _, rule := range rules {
		markMap[rule.Mark] = struct{}{}
		tableMap[rule.Table] = struct{}{}
	}

	routes, err := netlink.RouteListFiltered(nl.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE)
	if err != nil {
		return 0, fmt.Errorf("error while getting routes: %w", err)
	}
	for _, route := range routes {
		tableMap[route.Table] = struct{}{}
	}

	r.nh.mu.Lock()
	defer r.nh.mu.Unlock()
	for idx = r.startIdx; idx <= maxMark; idx++ {
		_, tableExists := tableMap[int(idx)]
		_, markExists := markMap[idx]
		_, reserved := r.nh.marks[idx]
		if tableExists || markExists || reserved {
			continue
		}
		if r.nh.marks == nil {
			r.nh.marks = make(map[uint32]struct{})
		}
		r.nh.marks[idx] = struct{}{}
		return idx, nil
	}
	return 0, fmt.Errorf("no free mark and routing table from %d (startMarkTableIndex) to %d", r.startIdx, maxMark)
}

func (r *IPSetToLink) enable() error {
	if r.enabled.Load() {
		return nil
	}
	if err := r.ipset.link(); err != nil {
		return err
	}
	if r.direct {
		state := directActive
		if r.ifaceName == Blackhole {
			state = directSuspended
		}
		r.enabled.Store(true)
		r.unstaged = true
		if err := r.nh.setDirect(r.ipset.ipsetName, state); err != nil {
			return err
		}
		r.unstaged = false
		return nil
	}

	idx, err := r.reserveMarkAndTable()
	if err != nil {
		return err
	}
	r.mark, r.table = idx, int(idx)
	r.enabled.Store(true)
	r.unstaged = true
	return r.install()
}

// install adds all parts of the link that are missing. Once the rules are
// staged, every later commit restores them, even if this one fails.
func (r *IPSetToLink) install() error {
	r.incomplete = true
	// Install the terminal blackhole route before making this table reachable.
	if err := r.insertIPRoute(); err != nil {
		return err
	}
	if err := r.insertIPRule(); err != nil {
		return err
	}
	if err := r.nh.stage(r.stageRules); err != nil {
		return err
	}
	r.unstaged = false
	if err := r.nh.commit(); err != nil {
		return err
	}
	r.incomplete = false
	return nil
}

func (r *IPSetToLink) Enable() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	err := r.enable()
	if err != nil {
		r.disable()
	} else {
		log.Debug().
			Int("table", r.table).
			Int("mark", int(r.mark)).
			Msg("using ip table and mark")
	}

	return err
}

// EnableSuspended enables the link in the state that SetInterface(Blackhole)
// leaves. Unlike Enable, it does not undo a failed attempt: whatever is staged
// holds the traffic as soon as a commit succeeds.
func (r *IPSetToLink) EnableSuspended() error {
	r.locker.Lock()
	defer r.locker.Unlock()
	r.ifaceName = Blackhole
	return r.enable()
}

// Enabled reports whether the link may own anything in the kernel.
func (r *IPSetToLink) Enabled() bool { return r.enabled.Load() }

func (r *IPSetToLink) disable() error {
	if !r.enabled.Load() {
		return nil
	}
	r.unstaged = true
	if r.direct {
		if err := r.nh.setDirect(r.ipset.ipsetName, directAbsent); err != nil {
			return err
		}
		r.ipset.linked.Store(false)
		r.enabled.Store(false)
		r.unstaged = false
		return nil
	}
	// Keep policy routes (including blackholes) while packets can still be
	// marked. If unlinking fails, retain them and allow a later cleanup retry.
	if err := r.nh.apply(r.stageRemoval); err != nil {
		return err
	}
	if err := r.deleteIPRule(); err != nil {
		return err
	}
	if err := r.deleteIPRoute(); err != nil {
		return err
	}
	r.nh.mu.Lock()
	delete(r.nh.marks, r.mark)
	r.nh.mu.Unlock()
	r.ipset.linked.Store(false)
	r.enabled.Store(false)
	r.unstaged = false
	return nil
}

// Linked reports whether the rules of the link belong to the desired firewall
// state. A tier may refer only to linked sets.
func (r *IPSetToLink) Linked() bool {
	r.locker.Lock()
	defer r.locker.Unlock()
	return r.enabled.Load() && !r.unstaged
}

// Direct reports the mode of the link, which is fixed at creation.
func (r *IPSetToLink) Direct() bool { return r.direct }

// SetInterface keeps the mark, table and live ipset. During the transition the
// blackhole default remains installed, so there is no fall-through to WAN.
// After a failed removal it restores the whole link. A link that is not enabled
// only takes the name.
func (r *IPSetToLink) SetInterface(name string) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	if r.ifaceName == name && !r.unstaged && !r.incomplete {
		return nil
	}
	if r.direct {
		// A direct set has no table to blackhole. Suspending withdraws its
		// exemption instead, so unverified addresses follow the remaining rule
		// sets rather than bypassing VPN; Direct restores the exemption.
		if name != Blackhole && name != Direct {
			return fmt.Errorf("switching between direct and %s routing requires a new routing link", name)
		}
		if r.enabled.Load() {
			state := directSuspended
			if name == Direct {
				state = directActive
			}
			if err := r.nh.setDirect(r.ipset.ipsetName, state); err != nil {
				return err
			}
			r.unstaged = false
		}
		r.ifaceName = name
		return nil
	}
	if name == Direct {
		return fmt.Errorf("switching between %s and direct routing requires a new routing link", r.ifaceName)
	}
	if !r.enabled.Load() {
		r.ifaceName = name
		return nil
	}
	previous := r.ifaceName
	apply := func(name string) error {
		r.incomplete = true
		// Remove only the active routes; the fallback must survive a missing,
		// down or IPv4-only replacement VPN.
		for _, routes := range []*[2]*netlink.Route{&r.ip4Route, &r.ip6Route} {
			if routes[1] != nil {
				if err := netlink.RouteDel(routes[1]); err != nil && !errors.Is(err, unix.ESRCH) {
					return err
				}
				routes[1] = nil
			}
		}
		r.ifaceName = name
		if r.unstaged {
			return r.install()
		}
		if err := r.insertIPRoute(); err != nil {
			return err
		}
		if err := r.nh.apply(r.stageInterface); err != nil {
			return err
		}
		r.incomplete = false
		return nil
	}
	if err := apply(name); err != nil {
		return errors.Join(err, apply(previous))
	}
	return nil
}

func (r *IPSetToLink) Disable() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	return r.disable()
}

func (r *IPSetToLink) ClearIfDisabled() error {
	r.locker.Lock()
	defer r.locker.Unlock()

	if r.enabled.Load() {
		return nil
	}

	var errs []error
	errs = append(errs, r.deleteIPRoute())
	errs = append(errs, r.deleteIPRule())
	errs = append(errs, r.nh.apply(r.stageRemoval))
	return errors.Join(errs...)
}

func (nh *Helper) IPSetToLink(name string, ifaceName string, ipset *IPSet, subscription bool) *IPSetToLink {
	routingChain := nh.ChainPrefix + "GROUPS"
	if subscription {
		routingChain = nh.ChainPrefix + "SUBS"
	}
	return &IPSetToLink{
		direct:       ifaceName == Direct,
		routingChain: routingChain,
		nh:           nh,
		chainName:    nh.ChainPrefix + name,
		ifaceName:    ifaceName,
		ipset:        ipset,
		startIdx:     nh.StartIdx,
	}
}
