//go:build testing

package netfilterTools

import (
	"bytes"
	"errors"
	"net"
	"reflect"
	"testing"

	"magitrickle/utils/iptables"
)

func guardHelper(t *testing.T, executable iptables.Executable, addresses *[]net.Addr) *Helper {
	t.Helper()
	ipt := iptables.NewIPTables(executable)
	nh := &Helper{ChainPrefix: "MT_", IpsetPrefix: "mt_"}
	if executable.Proto() == iptables.ProtocolIPv4 {
		nh.IPTables4 = ipt
	} else {
		nh.IPTables6 = ipt
	}
	nh.guard = egressGuard{table: "raw_out", listAddrs: func() ([]net.Addr, error) { return *addresses, nil }}
	for table, chain := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD", "nat": "POSTROUTING"} {
		must(t, ipt.RegisterChainPatch(table, chain))
	}
	must(t, nh.InitRouting())
	must(t, nh.InitEgressGuard())
	return nh
}

func ipNets(t *testing.T, cidrs ...string) (addresses []net.Addr) {
	t.Helper()
	for _, cidr := range cidrs {
		ip, network, err := net.ParseCIDR(cidr)
		must(t, err)
		addresses = append(addresses, &net.IPNet{IP: ip, Mask: network.Mask})
	}
	return addresses
}

func TestEgressGuardFollowsRuleSets(t *testing.T) {
	for _, family := range []struct {
		proto           iptables.Protocol
		suffix          string
		router, moved   string
		wanted, wanted2 string
	}{
		{iptables.ProtocolIPv4, "_4", "192.168.1.1/24", "203.0.113.9/32", "192.168.1.1", "203.0.113.9"},
		{iptables.ProtocolIPv6, "_6", "2001:db8::1/64", "2001:db8:9::9/64", "2001:db8::1", "2001:db8:9::9"},
	} {
		fake := iptables.NewFakeIPTables(family.proto)
		addresses := ipNets(t, "127.0.0.1/8", "::1/128", "fe80::1/64", family.router)
		nh := guardHelper(t, fake, &addresses)
		ipt := nh.IPTables4
		if ipt == nil {
			ipt = nh.IPTables6
		}
		check := func(chain string, want ...[]string) {
			t.Helper()
			if want == nil {
				want = [][]string{}
			}
			if got := fake.GetRules("raw_out", chain); !reflect.DeepEqual(got, want) {
				t.Fatalf("%s =\n%v\nwant\n%v", chain, got, want)
			}
		}
		reply := []string{"-m", "conntrack", "--ctdir", "REPLY", "-j", "RETURN"}
		block := func(name string) []string {
			return []string{"-m", "set", "--match-set", "mt_" + name + family.suffix, "dst", "-j", "MT_BLOCK"}
		}
		local := func(address string) []string {
			return []string{"-m", "conntrack", "--ctorigsrc", address, "-j", "RETURN"}
		}
		drop := []string{"-j", "DROP"}
		check("POSTROUTING", []string{"!", "-o", "lo", "-j", "MT_GUARD"})
		check("MT_GUARD") // Nothing to guard yet, nothing to check per packet.

		vpn := nh.IPSetToLink("a", "nwg0", nh.IPSet("a"), false)
		hole := nh.IPSetToLink("b", Blackhole, nh.IPSet("b"), true)
		vpn.mark, hole.mark = 101, 102
		must(t, vpn.insertIPTablesRules(ipt))
		must(t, hole.insertIPTablesRules(ipt))
		passVPN := []string{"-o", "nwg0", "-m", "mark", "--mark", "0x65", "-j", "RETURN"}
		check("MT_GUARD", reply, passVPN, block("a"), block("b"))
		check("MT_BLOCK", local(family.wanted), drop)

		// A direct set is exempt only while its exemption from marking is active.
		exempt := []string{"-m", "set", "--match-set", "mt_c" + family.suffix, "dst", "-j", "RETURN"}
		must(t, nh.setDirect("mt_c", directActive))
		check("MT_BLOCK", exempt, local(family.wanted), drop)
		must(t, nh.setDirect("mt_c", directSuspended))
		check("MT_BLOCK", local(family.wanted), drop)

		if outdated, err := nh.EgressGuardOutdated(); err != nil || outdated {
			t.Fatalf("unchanged addresses: outdated=%t, %v", outdated, err)
		}
		addresses = ipNets(t, family.moved)
		if outdated, err := nh.EgressGuardOutdated(); err != nil || !outdated {
			t.Fatalf("changed addresses: outdated=%t, %v", outdated, err)
		}
		must(t, nh.RefreshEgressGuard())
		check("MT_BLOCK", local(family.wanted2), drop)

		// The kernel refuses to destroy a set that a rule still references.
		must(t, vpn.deleteIPTablesRules(ipt))
		check("MT_GUARD", reply, block("b"))
		must(t, hole.deleteIPTablesRules(ipt))
		check("MT_GUARD")
		check("MT_BLOCK")

		must(t, nh.CleanIPTables())
		check("POSTROUTING")
		if fake.ChainExists("raw_out", "MT_GUARD") || fake.ChainExists("raw_out", "MT_BLOCK") {
			t.Fatal("cleanup left the guard chains")
		}
	}
}

// One family takes the new address, the other fails, and the address changes
// back before the retry. Comparing addresses alone would leave the first family
// with rules for an address the router no longer has.
func TestEgressGuardRefreshRecoversFromPartialFailure(t *testing.T) {
	fail := false
	v4, v6 := iptables.NewFakeIPTables(iptables.ProtocolIPv4), iptables.NewFakeIPTables(iptables.ProtocolIPv6)
	nh := &Helper{ChainPrefix: "MT_", IpsetPrefix: "mt_",
		IPTables4: iptables.NewIPTables(v4),
		IPTables6: iptables.NewIPTables(&failingRestore{v6, func() bool { return fail }})}
	first, second := ipNets(t, "192.0.2.1/24", "2001:db8::1/64"), ipNets(t, "192.0.2.2/24", "2001:db8::2/64")
	addresses := first
	nh.guard = egressGuard{table: "raw_out", listAddrs: func() ([]net.Addr, error) { return addresses, nil }}
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		must(t, ipt.RegisterChainPatch("mangle", "PREROUTING"))
	}
	must(t, nh.InitRouting())
	must(t, nh.InitEgressGuard())
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		must(t, nh.guardLink(ipt, "mt_a", guardedLink{"nwg0", 101}))
		must(t, ipt.Commit())
	}
	check := func(want4, want6 string) {
		t.Helper()
		for want, fake := range map[string]*iptables.FakeIPTables{want4: v4, want6: v6} {
			rules := fake.GetRules("raw_out", "MT_BLOCK")
			if len(rules) != 2 || rules[0][3] != want {
				t.Fatalf("family %d: %v, want %s", fake.Proto(), rules, want)
			}
		}
	}
	check("192.0.2.1", "2001:db8::1")

	addresses, fail = second, true
	if err := nh.RefreshEgressGuard(); err == nil {
		t.Fatal("failure was not reported")
	}
	check("192.0.2.2", "2001:db8::1")

	addresses, fail = first, false
	if outdated, err := nh.EgressGuardOutdated(); err != nil || !outdated {
		t.Fatalf("partial refresh was taken for a complete one: %t, %v", outdated, err)
	}
	must(t, nh.RefreshEgressGuard())
	check("192.0.2.1", "2001:db8::1")
	if outdated, err := nh.EgressGuardOutdated(); err != nil || outdated {
		t.Fatalf("still outdated after the repair: %t, %v", outdated, err)
	}
}

// noRawOut has no such table, or rejects our rules in it, as an incomplete
// kernel would.
type noRawOut struct {
	*iptables.FakeIPTables
	rulesOnly bool
}

func (f noRawOut) Restore(data []byte) error {
	if bytes.Contains(data, []byte("*raw_out")) && !f.rulesOnly {
		return iptables.FakeTableError("raw_out")
	}
	if bytes.Contains(data, []byte("-A POSTROUTING ! -o lo")) {
		return errors.New("no chain/target/match by that name")
	}
	return f.FakeIPTables.Restore(data)
}

func TestRoutingWorksWithoutEgressGuard(t *testing.T) {
	for _, rulesOnly := range []bool{false, true} {
		fake := noRawOut{iptables.NewFakeIPTables(iptables.ProtocolIPv4), rulesOnly}
		nh := &Helper{ChainPrefix: "MT_", IpsetPrefix: "mt_", IPTables4: iptables.NewIPTables(fake)}
		nh.guard = egressGuard{table: "raw_out", listAddrs: func() ([]net.Addr, error) { return ipNets(t, "192.168.1.1/24"), nil }}
		for table, chain := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD", "nat": "POSTROUTING"} {
			must(t, nh.IPTables4.RegisterChainPatch(table, chain))
		}
		must(t, nh.InitRouting())
		// A missing table is final. Anything else might pass, but not forever.
		attempts := 1
		for nh.InitEgressGuard() != nil {
			attempts++
		}
		if want := map[bool]int{false: 1, true: maxGuardFailures}[rulesOnly]; attempts != want {
			t.Fatalf("rulesOnly=%t: gave up after %d attempts, want %d", rulesOnly, attempts, want)
		}
		link := nh.IPSetToLink("a", "nwg0", nh.IPSet("a"), false)
		link.mark = 101
		must(t, link.insertIPTablesRules(nh.IPTables4))
		must(t, nh.setDirect("mt_c", directActive))
		if len(fake.GetRules("mangle", "MT_GROUPS")) != 1 || fake.ChainExists("raw_out", "MT_GUARD") {
			t.Fatalf("rulesOnly=%t: routing depends on the guard", rulesOnly)
		}
		if outdated, err := nh.EgressGuardOutdated(); err != nil || outdated || nh.EgressGuardPending() {
			t.Fatalf("inactive guard: outdated=%t, %v, pending=%t", outdated, err, nh.EgressGuardPending())
		}
	}
}

// A failure at startup must not leave a family unguarded until the restart. By
// the next attempt, rule sets are enabled and the addresses may have changed.
func TestEgressGuardInitRecoversFromTemporaryFailures(t *testing.T) {
	var listErr error
	fail := false
	v4, v6 := iptables.NewFakeIPTables(iptables.ProtocolIPv4), iptables.NewFakeIPTables(iptables.ProtocolIPv6)
	nh := &Helper{ChainPrefix: "MT_", IpsetPrefix: "mt_",
		IPTables4: iptables.NewIPTables(&failingRestore{v4, func() bool { return fail }}),
		IPTables6: iptables.NewIPTables(v6)}
	addresses := ipNets(t, "192.0.2.1/24", "2001:db8::1/64")
	nh.guard = egressGuard{table: "raw_out", listAddrs: func() ([]net.Addr, error) { return addresses, listErr }}
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		must(t, ipt.RegisterChainPatch("mangle", "PREROUTING"))
	}
	must(t, nh.InitRouting())

	attempt := func(wantErr, guarded4, guarded6 bool) {
		t.Helper()
		if err := nh.InitEgressGuard(); (err != nil) != wantErr || nh.EgressGuardPending() != wantErr {
			t.Fatalf("got %v, pending=%t", err, nh.EgressGuardPending())
		}
		for fake, want := range map[*iptables.FakeIPTables]bool{v4: guarded4, v6: guarded6} {
			if got := len(fake.GetRules("raw_out", "POSTROUTING")) == 1; got != want {
				t.Fatalf("family %d: guarded=%t, want %t", fake.Proto(), got, want)
			}
		}
	}
	listErr = errors.New("netlink: no buffer space")
	attempt(true, false, false)
	listErr, fail = nil, true
	attempt(true, false, true)

	fail = false
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		must(t, nh.guardLink(ipt, "mt_a", guardedLink{"nwg0", 101}))
		must(t, ipt.Commit())
	}
	addresses = ipNets(t, "192.0.2.2/24", "2001:db8::2/64")
	attempt(false, true, true)
	for want, fake := range map[string]*iptables.FakeIPTables{"192.0.2.2": v4, "2001:db8::1": v6} {
		if rules := fake.GetRules("raw_out", "MT_BLOCK"); len(rules) != 2 || rules[0][3] != want {
			t.Fatalf("family %d: %v, want %s", fake.Proto(), rules, want)
		}
	}
	// Enabling IPv4 must not hide that the IPv6 rules are now outdated.
	if outdated, err := nh.EgressGuardOutdated(); err != nil || !outdated {
		t.Fatalf("outdated=%t, %v", outdated, err)
	}
	must(t, nh.RefreshEgressGuard())
	if rules := v6.GetRules("raw_out", "MT_BLOCK"); rules[0][3] != "2001:db8::2" {
		t.Fatalf("IPv6 kept the old address: %v", rules)
	}
}
