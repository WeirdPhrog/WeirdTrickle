//go:build integration && linux

package netfilterTools

import (
	"bytes"
	"net"
	"net/netip"
	"os/exec"
	"strings"
	"testing"
	"time"

	"magitrickle/utils/iptables"

	"github.com/vishvananda/netlink"
)

type recordingIPTables struct {
	iptables.Executable
	restored bytes.Buffer
}

func (r *recordingIPTables) Restore(data []byte) error {
	r.restored.Write(data)
	return r.Executable.Restore(data)
}

// Run only inside a disposable network namespace (see CI). Mainline kernels
// have no raw_out table, so mangle POSTROUTING stands in for it. A bound source
// address that the helper does not know plays a LAN client: its packets start
// in OUTPUT, which this test links to the routing chain.
func TestRealRoutingEgressGuard(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(name string, args ...string) string {
		t.Helper()
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
		return string(out)
	}
	run("ip", "link", "set", "lo", "up")
	for name, address := range map[string][2]string{
		"eg-wan": {"203.0.113.1/24", "2001:db8:a::1/64"},
		"eg-vpn": {"198.18.0.1/24", "2001:db8:b::1/64"},
		"eg-alt": {"198.18.1.1/24", "2001:db8:e::1/64"},
	} {
		run("ip", "link", "add", name, "type", "dummy")
		defer exec.Command("ip", "link", "del", name).Run()
		run("ip", "link", "set", name, "up")
		run("ip", "addr", "add", address[0], "dev", name)
		run("ip", "-6", "addr", "add", address[1], "dev", name, "nodad")
	}
	run("ip", "route", "add", "default", "dev", "eg-wan")
	run("ip", "-6", "route", "add", "default", "dev", "eg-wan")
	for _, client := range []string{"192.0.2.77/32", "2001:db8:c::77/128"} {
		run("ip", "addr", "add", client, "dev", "lo")
		defer exec.Command("ip", "addr", "del", client, "dev", "lo").Run()
	}

	nh, err := New("EG_", "eg_", false, false, 50000)
	check(err)
	recorders := map[string]*recordingIPTables{
		"iptables":  {Executable: iptables.NewRealIPTables()},
		"ip6tables": {Executable: iptables.NewRealIP6Tables()},
	}
	nh.IPTables4 = iptables.NewIPTables(recorders["iptables"])
	nh.IPTables6 = iptables.NewIPTables(recorders["ip6tables"])
	nh.guard = egressGuard{table: "mangle", listAddrs: func() ([]net.Addr, error) {
		addrs, err := net.InterfaceAddrs()
		var router []net.Addr
		for _, addr := range addrs {
			if !strings.HasPrefix(addr.String(), "192.0.2.77/") && !strings.HasPrefix(addr.String(), "2001:db8:c::77/") {
				router = append(router, addr)
			}
		}
		return router, err
	}}
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		for table, chain := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD", "nat": "POSTROUTING"} {
			check(ipt.RegisterChainPatch(table, chain))
		}
		check(ipt.RegisterChainPatch("nat", "PREROUTING"))
	}
	check(nh.InitRouting())
	defer nh.CleanIPTables()
	check(nh.InitEgressGuard())
	if nh.guard.active != [2]bool{true, true} {
		t.Fatalf("guard is not active: %v", nh.guard.active)
	}

	set, direct := nh.IPSet("vpn"), nh.IPSet("direct")
	for s, prefixes := range map[*IPSet][]string{
		set:    {"198.51.100.0/24", "2001:db8:d::/64"},
		direct: {"198.51.100.99/32", "2001:db8:d::99/128"},
	} {
		check(s.Enable())
		defer s.Disable()
		for _, prefix := range prefixes {
			check(s.Add(netip.MustParsePrefix(prefix), time.Time{}))
		}
	}
	link := nh.IPSetToLink("vpn", "eg-vpn", set, false)
	check(link.Link("eg-vpn"))
	defer link.Disable()
	exemption := nh.IPSetToLink("direct", Direct, direct, false)
	check(exemption.Link(Direct))
	defer exemption.Disable()
	var lan []netlink.Addr
	for _, address := range []string{"192.0.2.1/24", "2001:db8:c::1/64"} {
		addr, err := netlink.ParseAddr(address)
		check(err)
		lan = append(lan, *addr)
	}
	remap := nh.PortRemap("DNSOR", 53, 3553, lan)
	check(remap.Enable())
	defer remap.Disable()

	for _, f := range []struct {
		command, flag, client, router, target, direct, other string
		ipt                                                  *iptables.IPTables
	}{
		{"iptables", "-4", "192.0.2.77", "203.0.113.1", "198.51.100.10", "198.51.100.99", "192.0.2.200", nh.IPTables4},
		{"ip6tables", "-6", "2001:db8:c::77", "2001:db8:a::1", "2001:db8:d::10", "2001:db8:d::99", "2001:db8:f::1", nh.IPTables6},
	} {
		run(f.command, "-t", "mangle", "-F", "OUTPUT")
		run(f.command, "-t", "mangle", "-A", "OUTPUT", "-j", "EG_ROUTE")
		for _, chain := range []string{"SEEN_WAN", "SEEN_VPN", "SEEN_ALT"} {
			run(f.command, "-t", "mangle", "-N", chain)
			// Appended after the guard, so dropped packets are never counted.
			run(f.command, "-t", "mangle", "-A", "POSTROUTING", "-p", "udp", "--dport", "53535", "-o", "eg-"+strings.ToLower(chain[5:]), "-j", chain)
		}
		// expect sends one new flow and names the interface it left through.
		expect := func(when, from, to, want string) {
			t.Helper()
			run(f.command, "-t", "mangle", "-Z", "POSTROUTING")
			conn, err := net.DialUDP("udp", &net.UDPAddr{IP: net.ParseIP(from)}, &net.UDPAddr{IP: net.ParseIP(to), Port: 53535})
			check(err)
			_, _ = conn.Write([]byte("guard")) // Reports EPERM when the guard drops it.
			_ = conn.Close()
			got := "none"
			for _, line := range strings.Split(run(f.command, "-t", "mangle", "-L", "POSTROUTING", "-nvx"), "\n") {
				if fields := strings.Fields(line); len(fields) > 2 && strings.HasPrefix(fields[2], "SEEN_") && fields[0] != "0" {
					got = strings.TrimPrefix(fields[2], "SEEN_")
				}
			}
			if got != want {
				t.Fatalf("%s, %s: %s -> %s left through %s, want %s\n%s", f.command, when, from, to, got, want,
					run(f.command, "-t", "mangle", "-S"))
			}
		}
		wipeMarks := func() {
			t.Helper()
			run(f.command, "-t", "mangle", "-F", "EG_ROUTE")
		}
		expect("routed", f.client, f.target, "VPN")
		expect("unmatched", f.client, f.other, "WAN")
		expect("direct", f.client, f.direct, "WAN")

		// The control: without the guard the same rebuild leaks into the WAN.
		wipeMarks()
		run(f.command, "-t", "mangle", "-D", "POSTROUTING", "!", "-o", "lo", "-j", "EG_GUARD")
		expect("rebuild without the guard", f.client, f.target, "WAN")
		run(f.command, "-t", "mangle", "-I", "POSTROUTING", "!", "-o", "lo", "-j", "EG_GUARD")
		expect("rebuild", f.client, f.target, "none")
		expect("rebuild, unmatched", f.client, f.other, "WAN")
		expect("rebuild, direct", f.client, f.direct, "WAN")
		expect("rebuild, router's own", f.router, f.target, "WAN")
		check(f.ipt.Commit()) // The netfilter.d hook.
		expect("restored", f.client, f.target, "VPN")

		// iptables-save must print our rules as we write them, or every hook
		// would rewrite the chains.
		recorder := recorders[f.command]
		recorder.restored.Reset()
		check(f.ipt.Commit())
		if recorder.restored.Len() != 0 {
			t.Fatalf("%s: unchanged rules were rewritten:\n%s", f.command, recorder.restored.String())
		}

		// A lost policy rule sends marked packets into the WAN.
		rule := link.ip4Rule
		if f.flag == "-6" {
			rule = link.ip6Rule
		}
		check(netlink.RuleDel(rule))
		expect("lost ip rule", f.client, f.target, "none")
		check(netlink.RuleAdd(rule))
		expect("restored ip rule", f.client, f.target, "VPN")
	}

	expectSwitched := func(iface string) {
		t.Helper()
		check(link.SetInterface(iface))
		for command := range recorders {
			rules := run(command, "-t", "mangle", "-S", "EG_GUARD")
			if strings.Contains(rules, "-o "+iface+" ") != (iface != Blackhole) || strings.Contains(rules, "-o eg-vpn ") != (iface == "eg-vpn") {
				t.Fatalf("%s: guard did not follow the interface %s:\n%s", command, iface, rules)
			}
		}
	}
	expectSwitched("eg-alt")
	expectSwitched(Blackhole)
	expectSwitched("eg-vpn")

	// Stopping must release the sets before they are destroyed.
	check(link.Disable())
	check(exemption.Disable())
	check(set.Disable())
	check(direct.Disable())
	check(nh.CleanIPTables())
	for command := range recorders {
		if rules := run(command, "-t", "mangle", "-S"); strings.Contains(rules, "EG_") {
			t.Fatalf("%s: cleanup left rules:\n%s", command, rules)
		}
	}
}
