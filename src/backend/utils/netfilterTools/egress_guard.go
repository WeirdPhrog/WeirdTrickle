package netfilterTools

import (
	"errors"
	"fmt"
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
}

type guardedLink struct {
	iface string
	mark  uint32
}

// InitEgressGuard enables the guard for every family that has the table.
// Routing works without it, so a failure is only reported. Call once after
// InitRouting, before enabling any rule sets.
func (nh *Helper) InitEgressGuard() {
	if nh.guard.table == "" {
		return
	}
	nh.mu.Lock()
	defer nh.mu.Unlock()
	addresses, err := nh.guard.routerAddresses()
	if err != nil {
		log.Warn().Err(err).Msg("egress guard is disabled")
		return
	}
	nh.guard.addresses = addresses
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		if ipt == nil {
			continue
		}
		family := "IPv4"
		if ipt.Proto() == iptables.ProtocolIPv6 {
			family = "IPv6"
		}
		if err := nh.initGuardLocked(ipt); err != nil {
			log.Warn().Err(err).Str("family", family).Msg("egress guard is disabled")
			continue
		}
		log.Info().Str("family", family).Str("table", nh.guard.table).Msg("egress guard is enabled")
	}
}

func (nh *Helper) initGuardLocked(ipt *iptables.IPTables) error {
	table := nh.guard.table
	if err := ipt.Probe(table); err != nil {
		if !loadGuardModule(ipt.Proto()) {
			return err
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
