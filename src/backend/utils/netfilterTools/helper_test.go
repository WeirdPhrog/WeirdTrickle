//go:build testing

package netfilterTools

import (
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"

	"magitrickle/utils/iptables"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
)

type unavailableIPTables struct {
	*iptables.FakeIPTables
	err error
}

func (f *unavailableIPTables) Restore(data []byte) error {
	if f.err != nil {
		return f.err
	}
	return f.FakeIPTables.Restore(data)
}

func TestDropUnavailableIPv6(t *testing.T) {
	missing := errors.New("can't initialize ip6tables table `nat': Table does not exist")
	for _, tc := range []struct {
		name             string
		err              error
		ipv4             bool
		wantIPv6, wantOK bool
	}{
		{"working", nil, true, true, true},
		{"missing table", missing, true, false, true},
		{"missing table without IPv4", missing, false, true, false},
		{"busy lock", iptables.FakeLockError(), true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				nh := &Helper{ChainPrefix: "MT_", IpsetPrefix: "mt_"}
				nh.IPTables6 = iptables.NewIPTables(&unavailableIPTables{iptables.NewFakeIPTables(iptables.ProtocolIPv6), tc.err})
				if tc.ipv4 {
					nh.IPTables4 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))
				}
				err := nh.DropUnavailableIPv6()
				if (err == nil) != tc.wantOK || (nh.IPTables6 != nil) != tc.wantIPv6 {
					t.Fatalf("err=%v, IPv6 kept=%t", err, nh.IPTables6 != nil)
				}
			})
		})
	}
}

func TestIPSetSkipsFamiliesWithoutIPTables(t *testing.T) {
	v4, v6 := netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("2001:db8::/32")
	nh := &Helper{IpsetPrefix: "mt_", IPTables4: iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))}
	set := nh.IPSet("x")
	if set.familyOf(v4) == nil || set.familyOf(v6) != nil {
		t.Fatalf("unexpected families: %+v", set.families)
	}
	// Must return before reaching the kernel, where the set does not exist.
	set.enabled.Store(true)
	must(t, set.Add(v6, nil))
	must(t, set.Del(v6))
	nh.IPTables6 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv6))
	if set := nh.IPSet("x"); set.familyOf(v4) == nil || set.familyOf(v6) == nil {
		t.Fatalf("unexpected families: %+v", set.families)
	}
}

func TestMarkRules(t *testing.T) {
	full, partial := uint32(0xffffffff), uint32(0xff)
	ours := func(change func(*netlink.Rule)) netlink.Rule {
		rule := netlink.NewRule()
		rule.Family, rule.Mark, rule.Table = nl.FAMILY_V4, 101, 101
		change(rule)
		return *rule
	}
	want := ruleKey{nl.FAMILY_V4, 101, 101}
	for name, tc := range map[string]struct {
		rule  netlink.Rule
		found bool
	}{
		"ours":            {ours(func(*netlink.Rule) {}), true},
		"full mask":       {ours(func(r *netlink.Rule) { r.Mask = &full }), true},
		"partial mask":    {ours(func(r *netlink.Rule) { r.Mask = &partial }), false},
		"other table":     {ours(func(r *netlink.Rule) { r.Table = 254 }), false},
		"other family":    {ours(func(r *netlink.Rule) { r.Family = nl.FAMILY_V6 }), false},
		"input interface": {ours(func(r *netlink.Rule) { r.IifName = "br0" }), false},
		"inverted":        {ours(func(r *netlink.Rule) { r.Invert = true }), false},
	} {
		if markRules([]netlink.Rule{tc.rule})[want] != tc.found {
			t.Errorf("%s: found=%t, want %t", name, !tc.found, tc.found)
		}
	}
}
