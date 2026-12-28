package netfilterTools

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"slices"

	"magitrickle/utils/iptables"

	"github.com/rs/zerolog/log"
)

// egressGuard drops matched packets that leave through anything but the
// interface of their rule set. Keenetic rebuilds filter, mangle and nat on its
// own, and until the netfilter.d hook restores our marks, matched traffic would
// follow the main table into the WAN. The guard lives in a table that such a
// rebuild leaves alone. It fails closed: if the daemon dies and the marks are
// lost, matched traffic stays blocked until the next start.
type egressGuard struct {
	table     string  // empty if the platform has no such table
	active    [2]bool // by iptables.Protocol
	links     map[string]guardedLink
	addresses [2][]string // the router's own
	listAddrs func() ([]net.Addr, error)

	repairPending bool // a failed refresh left the kernel state unknown

	settled  [2]bool // enabled or given up, by iptables.Protocol
	failures [2]int
}

// Some failures never pass, such as a match the kernel lacks. Do not keep
// rewriting the firewall and logging errors because of them.
const maxGuardFailures = 10

type guardedLink struct {
	iface string
	mark  uint32
}

// EgressGuardPending reports whether InitEgressGuard should be called again.
func (nh *Helper) EgressGuardPending() bool {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	return nh.guardPendingLocked(nh.IPTables4) || nh.guardPendingLocked(nh.IPTables6)
}

func (nh *Helper) guardPendingLocked(ipt *iptables.IPTables) bool {
	return nh.guard.table != "" && ipt != nil && !nh.guard.settled[ipt.Proto()]
}

// InitEgressGuard enables the guard for every family that has the table.
// Routing works without it, so a missing table is only logged. An error means
// that a family is still unguarded and the call is worth repeating. Call after
// InitRouting. A commit includes every table, so no other firewall change may
// be in progress.
func (nh *Helper) InitEgressGuard() error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	if !nh.guardPendingLocked(nh.IPTables4) && !nh.guardPendingLocked(nh.IPTables6) {
		return nil
	}
	addresses, err := nh.guard.routerAddresses()
	if err != nil {
		return fmt.Errorf("failed to enable egress guard: %w", err)
	}
	var errs []error
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		if !nh.guardPendingLocked(ipt) {
			continue
		}
		proto, family := ipt.Proto(), "IPv4"
		if proto == iptables.ProtocolIPv6 {
			family = "IPv6"
		}
		// The other family may be active with older addresses. Leave those for
		// EgressGuardOutdated to notice.
		nh.guard.addresses[proto] = addresses[proto]
		err := nh.initGuardLocked(ipt)
		if err == nil {
			nh.guard.settled[proto] = true
			log.Info().Str("family", family).Str("table", nh.guard.table).Msg("egress guard is enabled")
			continue
		}
		nh.guard.failures[proto]++
		if errors.Is(err, iptables.ErrUnavailable) || nh.guard.failures[proto] >= maxGuardFailures {
			nh.guard.settled[proto] = true
			log.Warn().Err(err).Str("family", family).Msg("egress guard is disabled")
			continue
		}
		errs = append(errs, fmt.Errorf("failed to enable %s egress guard: %w", family, err))
	}
	return errors.Join(errs...)
}

func (nh *Helper) initGuardLocked(ipt *iptables.IPTables) error {
	table := nh.guard.table
	if err := ipt.Probe(table); err != nil {
		switch loadErr := loadGuardModule(ipt.Proto()); {
		case errors.Is(loadErr, fs.ErrNotExist):
			return err
		case loadErr != nil:
			// The table may be missing only because of this failure.
			return fmt.Errorf("%v; failed to load its module: %w", err, loadErr)
		}
		if err := ipt.Probe(table); err != nil {
			return err
		}
	}
	jump := []string{"!", "-o", "lo", "-j", nh.ChainPrefix + "GUARD"}
	if err := ipt.RegisterChainPatch(table, "POSTROUTING"); err != nil {
		return err
	}
	nh.guard.active[ipt.Proto()] = true
	err := errors.Join(nh.stageGuardLocked(ipt), ipt.Append(table, "POSTROUTING", jump...))
	if err == nil {
		err = ipt.Commit()
	}
	if err == nil {
		return nil
	}
	// Leave nothing behind that could fail the commits of the other tables.
	nh.guard.active[ipt.Proto()] = false
	return errors.Join(err,
		ipt.Delete(table, "POSTROUTING", jump...),
		ipt.RegisterChainDelete(table, nh.ChainPrefix+"GUARD"),
		ipt.RegisterChainDelete(table, nh.ChainPrefix+"BLOCK"),
		ipt.Commit())
}

// guardLink and unguardLink stage the change for one family. The caller commits
// it together with the marks it belongs to.
func (nh *Helper) guardLink(ipt *iptables.IPTables, ipsetName string, link guardedLink) error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	if nh.guard.links == nil {
		nh.guard.links = make(map[string]guardedLink)
	}
	nh.guard.links[ipsetName] = link
	return nh.stageGuardLocked(ipt)
}

func (nh *Helper) unguardLink(ipt *iptables.IPTables, ipsetName string) error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	delete(nh.guard.links, ipsetName)
	return nh.stageGuardLocked(ipt)
}

// stageGuardLocked rebuilds both guard chains. Any of our marks on its own
// interface passes, whichever set it belongs to, so the order of groups and
// subscriptions does not matter here. The exceptions are checked last, only
// for packets about to bypass their VPN.
func (nh *Helper) stageGuardLocked(ipt *iptables.IPTables) error {
	if !nh.guard.active[ipt.Proto()] {
		return nil
	}
	suffix, blockChain := setSuffix(ipt), nh.ChainPrefix+"BLOCK"
	matched := func(name, target string) []string {
		return []string{"-m", "set", "--match-set", name + suffix, "dst", "-j", target}
	}
	var guard, block [][]string
	if names := slices.Sorted(maps.Keys(nh.guard.links)); len(names) > 0 {
		guard = append(guard, []string{"-m", "conntrack", "--ctdir", "REPLY", "-j", "RETURN"})
		for _, name := range names {
			if link := nh.guard.links[name]; link.iface != Blackhole {
				guard = append(guard, []string{"-o", link.iface, "-m", "mark", "--mark", fmt.Sprintf("%#x", link.mark), "-j", "RETURN"})
			}
		}
		for _, name := range names {
			guard = append(guard, matched(name, blockChain))
		}
		for _, name := range nh.directSetNamesLocked() {
			block = append(block, matched(name, "RETURN"))
		}
		// The router's own traffic is never marked. The original source also
		// identifies tunnel packets that no local socket owns.
		for _, address := range nh.guard.addresses[ipt.Proto()] {
			block = append(block, []string{"-m", "conntrack", "--ctorigsrc", address, "-j", "RETURN"})
		}
		block = append(block, []string{"-j", "DROP"})
	}
	for chain, rules := range map[string][][]string{nh.ChainPrefix + "GUARD": guard, blockChain: block} {
		if err := ipt.RegisterChainOverride(nh.guard.table, chain); err != nil {
			return err
		}
		for _, rule := range rules {
			if err := ipt.Append(nh.guard.table, chain, rule...); err != nil {
				return err
			}
		}
	}
	return nil
}

// EgressGuardOutdated reports whether the router's addresses changed or the
// last refresh failed.
func (nh *Helper) EgressGuardOutdated() (bool, error) {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	if nh.guard.active == [2]bool{} {
		return false, nil
	}
	addresses, err := nh.guard.routerAddresses()
	if err != nil {
		return false, err
	}
	if nh.guard.repairPending {
		return true, nil
	}
	for family, active := range nh.guard.active {
		if active && !slices.Equal(addresses[family], nh.guard.addresses[family]) {
			return true, nil
		}
	}
	return false, nil
}

// RefreshEgressGuard applies the current router addresses. A commit includes
// every table, so no other firewall change may be in progress. If one family
// fails, the other may already have the new rules. Both are then committed
// again, even if the addresses have changed back in the meantime.
func (nh *Helper) RefreshEgressGuard() error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	addresses, err := nh.guard.routerAddresses()
	if err != nil {
		return err
	}
	nh.guard.addresses, nh.guard.repairPending = addresses, false
	var errs []error
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		if ipt == nil || !nh.guard.active[ipt.Proto()] {
			continue
		}
		err := nh.stageGuardLocked(ipt)
		if err == nil {
			err = ipt.Commit()
		}
		if err != nil {
			nh.guard.repairPending = true
			errs = append(errs, fmt.Errorf("failed to refresh egress guard: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (g *egressGuard) routerAddresses() (addresses [2][]string, err error) {
	listAddrs := g.listAddrs
	if listAddrs == nil {
		listAddrs = net.InterfaceAddrs
	}
	list, err := listAddrs()
	if err != nil {
		return addresses, fmt.Errorf("listing router addresses: %w", err)
	}
	for _, item := range list {
		ipNet, ok := item.(*net.IPNet)
		if !ok {
			continue
		}
		addr, _ := netip.AddrFromSlice(ipNet.IP)
		addr = addr.Unmap()
		// Loopback and link-local sources never reach a routed destination.
		if !addr.IsGlobalUnicast() {
			continue
		}
		family := iptables.ProtocolIPv6
		if addr.Is4() {
			family = iptables.ProtocolIPv4
		}
		addresses[family] = append(addresses[family], addr.String())
	}
	for family := range addresses {
		slices.Sort(addresses[family])
		addresses[family] = slices.Compact(addresses[family])
	}
	return addresses, nil
}
