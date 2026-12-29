//go:build integration && linux

package netfilterTools

import (
	"net"
	"os"
	"os/exec"
	"testing"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Run only in the disposable namespace used by the real routing CI tests.
func TestRealRoutingRouteRefresh(t *testing.T) {
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("ip", args...).CombinedOutput(); err != nil {
			t.Fatalf("ip %v: %v\n%s", args, err, out)
		}
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	createInterface := func() netlink.Link {
		t.Helper()
		run("link", "add", "mt-refresh", "type", "dummy")
		run("link", "set", "mt-refresh", "up")
		run("addr", "add", "192.0.2.2/24", "dev", "mt-refresh")
		run("-6", "addr", "add", "2001:db8:4::2/64", "dev", "mt-refresh", "nodad")
		run("route", "add", "default", "via", "192.0.2.1", "dev", "mt-refresh")
		run("-6", "route", "add", "default", "via", "2001:db8:4::1", "dev", "mt-refresh")
		iface, err := netlink.LinkByName("mt-refresh")
		check(err)
		return iface
	}
	iface := createInterface()
	defer exec.Command("ip", "link", "del", "mt-refresh").Run()
	routing := &IPSetToLink{ifaceName: "mt-refresh", table: 12345}
	families := []struct {
		family int
		gw     string
		bits   int
	}{
		{nl.FAMILY_V4, "192.0.2.1", 32},
		{nl.FAMILY_V6, "2001:db8:4::1", 128},
	}
	current := make([]*netlink.Route, len(families))
	assertRoute := func(family, index int, gateway net.IP) {
		t.Helper()
		routes, err := netlink.RouteListFiltered(family, &netlink.Route{Table: routing.table}, netlink.RT_FILTER_TABLE)
		check(err)
		active, blackhole := 0, 0
		for _, route := range routes {
			if route.Type == unix.RTN_BLACKHOLE && route.Priority == 20 {
				blackhole++
			}
			if route.Priority == 10 && route.LinkIndex == index && route.Gw.Equal(gateway) {
				active++
			}
		}
		if active != 1 || blackhole != 1 {
			t.Fatalf("family %d: expected active route and blackhole, got %+v", family, routes)
		}
	}
	for i, family := range families {
		check(netlink.RouteAdd(&netlink.Route{Table: routing.table, Family: family.family, Type: unix.RTN_BLACKHOLE, Priority: 20, Dst: &net.IPNet{IP: make(net.IP, family.bits/8), Mask: net.CIDRMask(0, family.bits)}}))
		var err error
		current[i], err = routing.updateIfaceRoute(iface, family.family, nil, nil)
		check(err)
		assertRoute(family.family, iface.Attrs().Index, net.ParseIP(family.gw))
		// The cached route still exists in Go, but the kernel has removed it.
		check(netlink.RouteDel(current[i]))
		current[i], err = routing.updateIfaceRoute(iface, family.family, current[i], nil)
		check(err)
		assertRoute(family.family, iface.Attrs().Index, net.ParseIP(family.gw))
	}
	oldIndex := iface.Attrs().Index
	run("link", "del", "mt-refresh")
	iface = createInterface()
	if iface.Attrs().Index == oldIndex {
		t.Fatal("test interface did not receive a new index")
	}
	for i, family := range families {
		var err error
		current[i], err = routing.updateIfaceRoute(iface, family.family, current[i], nil)
		check(err)
		assertRoute(family.family, iface.Attrs().Index, net.ParseIP(family.gw))
	}

	// DHCP installs a gateway after the last address event. The periodic
	// check must detect it, including when both families share a table.
	nh, err := New("RT_", "rt_", false, false, 12000)
	check(err)
	routing.nh = nh
	routing.enabled.Store(true)
	routing.ip4Route[1], routing.ip6Route[1] = current[0], current[1]
	refresh := func() {
		t.Helper()
		snapshot, err := ReadRouteSnapshot()
		check(err)
		check(routing.RefreshRoutes(iface, snapshot))
	}
	run("route", "del", "default", "via", "192.0.2.1", "dev", "mt-refresh")
	routing.ip4Route[1], err = routing.updateIfaceRoute(iface, nl.FAMILY_V4, current[0], nil)
	check(err)
	assertRoute(nl.FAMILY_V4, iface.Attrs().Index, nil)
	run("route", "add", "default", "via", "192.0.2.1", "dev", "mt-refresh")
	refresh()
	assertRoute(nl.FAMILY_V4, iface.Attrs().Index, net.ParseIP("192.0.2.1"))
	healthy4, healthy6 := routing.ip4Route[1], routing.ip6Route[1]
	refresh()
	if healthy4 != routing.ip4Route[1] || healthy6 != routing.ip6Route[1] {
		t.Fatal("periodic refresh rewrote an intact route")
	}
	check(netlink.RouteDel(healthy6))
	run("route", "del", "blackhole", "default", "table", "12345", "metric", "20")
	refresh()
	for _, family := range families {
		assertRoute(family.family, iface.Attrs().Index, net.ParseIP(family.gw))
	}
	if healthy4 != routing.ip4Route[1] {
		t.Fatal("blackhole or IPv6 recovery rewrote the working IPv4 route")
	}

	// Firmware can drop policy rules. Without them marked traffic would use the
	// main table, and with it the WAN, including for blackhole rule sets.
	routing.mark = uint32(routing.table)
	check(routing.insertIPRule())
	defer routing.deleteIPRule()
	countRules := func() map[int]int {
		t.Helper()
		rules, err := netlink.RuleList(nl.FAMILY_ALL)
		check(err)
		found := map[int]int{}
		for _, rule := range rules {
			if rule.Mark == routing.mark && rule.Table == routing.table {
				found[rule.Family]++
			}
		}
		return found
	}
	for _, name := range []string{"mt-refresh", Blackhole} {
		routing.ifaceName = name
		link := iface
		if name == Blackhole {
			link = nil
		}
		for _, missing := range [][]string{{"-4"}, {"-6"}, {"-4", "-6"}, nil} {
			for _, family := range missing {
				run(family, "rule", "del", "fwmark", "12345", "lookup", "12345")
			}
			snapshot, err := ReadRouteSnapshot()
			check(err)
			check(routing.RefreshRoutes(link, snapshot))
			if got := countRules(); got[nl.FAMILY_V4] != 1 || got[nl.FAMILY_V6] != 1 {
				t.Fatalf("%s: policy rules after losing %v: %v", name, missing, got)
			}
		}
	}

	// The kernel refuses IPv6 routes when IPv6 is off on the interface. That is
	// like an interface without IPv6, not a failure.
	check(os.WriteFile("/proc/sys/net/ipv6/conf/mt-refresh/disable_ipv6", []byte("1"), 0))
	if route, err := routing.updateIfaceRoute(iface, nl.FAMILY_V6, nil, nil); err != nil || route != nil {
		t.Fatalf("interface with IPv6 switched off: %v, %v", route, err)
	}
}
