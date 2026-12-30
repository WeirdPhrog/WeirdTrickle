//go:build integration && linux

package netfilterTools

import (
	"errors"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"magitrickle/utils/iptables"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestRealRoutingLargeIPSetReplacement(t *testing.T) {
	nh, err := New("LG_", "large_", false, false, 13000)
	if err != nil {
		t.Fatal(err)
	}
	set := nh.IPSet("sub")
	if err := set.Enable(); err != nil {
		t.Fatal(err)
	}
	defer set.Disable()
	addresses := make(map[netip.Prefix]time.Time, 65537)
	for i := 0; i < 65537; i++ {
		addresses[netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 32)] = time.Time{}
	}
	if _, _, err := set.Replace(addresses, false); err != nil {
		t.Fatal(err)
	}
	stored, err := set.List()
	if err != nil || len(stored) != len(addresses) {
		t.Fatalf("large subscription truncated: %d/%d: %v", len(stored), len(addresses), err)
	}
	if _, intact, err := set.Replace(map[netip.Prefix]time.Time{netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), 255): {}}, false); err == nil || !intact {
		t.Fatalf("invalid replacement accepted or the active set given up: %v", err)
	}
	stored, err = set.List()
	if err != nil || len(stored) != len(addresses) {
		t.Fatalf("failed replacement damaged the active set: %d: %v", len(stored), err)
	}
}

// A router without ip6tables gets no IPv6 sets, and IPv6 entries do not fail.
func TestRealRoutingIPv4OnlyIPSet(t *testing.T) {
	nh, err := New("LG_", "only4_", false, true, 13000)
	if err != nil {
		t.Fatal(err)
	}
	set := nh.IPSet("sub")
	if err := set.Enable(); err != nil {
		t.Fatal(err)
	}
	defer set.Disable()
	v4, v6 := netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("2001:db8::1/128")
	if _, _, err := set.Replace(map[netip.Prefix]time.Time{v4: {}, v6: {}}, false); err != nil {
		t.Fatal(err)
	}
	if err := set.Add(v6, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := set.Del(v6); err != nil {
		t.Fatal(err)
	}
	stored, err := set.List()
	if _, ok := stored[v4]; err != nil || !ok || len(stored) != 1 {
		t.Fatalf("unexpected entries: %v: %v", stored, err)
	}
	sets, err := listIPSets()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sets {
		if s.SetName == "only4_sub_6" || s.SetName == "only4_sub_t6" {
			t.Fatalf("created %s without ip6tables", s.SetName)
		}
	}
}

// Old kernels wait before each removal of an ipset, also of one that does not
// exist. With many groups that would delay the end of the service by seconds.
func TestRealRoutingDisableDestroysOwnSetsOnly(t *testing.T) {
	var destroyed []string
	ipsetDestroy = func(name string) error {
		destroyed = append(destroyed, name)
		return netlink.IpsetDestroy(name)
	}
	defer func() { ipsetDestroy = netlink.IpsetDestroy }()
	nh := &Helper{IpsetPrefix: "ds_"}
	nh.IPTables4 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))
	nh.IPTables6 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv6))
	for kept, want := range [][]string{
		{"ds_x_4", "ds_x_6"},
		{"ds_x_4", "ds_x_6", "ds_x_t4", "ds_x_t6"},
		{"ds_x_4", "ds_x_6", "ds_x_t4", "ds_x_t6", "ds_x_u4", "ds_x_u6"},
	} {
		set := nh.IPSet("x")
		if err := errors.Join(set.Enable(), set.link()); err != nil {
			t.Fatal(err)
		}
		for range kept {
			if former, _, err := set.Replace(nil, true); err != nil || former == nil {
				t.Fatalf("no former content: %v", err)
			}
		}
		if _, _, err := set.Replace(nil, false); err != nil {
			t.Fatal(err)
		}
		destroyed = nil
		if err := set.Disable(); err != nil {
			t.Fatal(err)
		}
		if slices.Sort(destroyed); !slices.Equal(destroyed, want) {
			t.Fatalf("destroyed %v, want %v", destroyed, want)
		}
		sets, err := listIPSets()
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range sets {
			if strings.HasPrefix(s.SetName, nh.IpsetPrefix) {
				t.Fatalf("%s is left", s.SetName)
			}
		}
	}
}

// A set of a previous instance may be busy at the start. No rule set gives it up
// later, not even one with the same name if it is a spare set.
func TestRealRoutingBusyStaleSetIsDestroyedLater(t *testing.T) {
	defer func() { ipsetDestroy = netlink.IpsetDestroy }()
	stale := []string{"st_gone_4", "st_x_4", "st_x_t4"}
	for _, name := range stale {
		if err := netlink.IpsetCreate(name, "hash:net", netlink.IpsetCreateOptions{}); err != nil {
			t.Fatal(err)
		}
		defer netlink.IpsetDestroy(name)
	}
	left := func() (names []string) {
		t.Helper()
		sets, err := listIPSets()
		if err != nil {
			t.Fatal(err)
		}
		for _, set := range sets {
			if strings.HasPrefix(set.SetName, "st_") {
				names = append(names, set.SetName)
			}
		}
		slices.Sort(names)
		return names
	}
	nh := &Helper{IpsetPrefix: "st_"}
	nh.IPTables4 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))
	ipsetDestroy = func(string) error { return unix.EBUSY }
	if err := nh.CleanIPSets(); !errors.Is(err, unix.EBUSY) {
		t.Fatalf("busy sets were not reported: %v", err)
	}
	set := nh.IPSet("x")
	if err := set.Enable(); err != nil {
		t.Fatal(err)
	}
	ipsetDestroy = netlink.IpsetDestroy
	if names := left(); !slices.Equal(names, stale) {
		t.Fatalf("the test has %v, want %v", names, stale)
	}
	// The rule set has taken over the set with its name.
	if err := nh.DestroyUnusedIPSets(); err != nil {
		t.Fatal(err)
	}
	if names := left(); !slices.Equal(names, []string{"st_x_4"}) {
		t.Fatalf("%v are left, want only the set in use", names)
	}
	if err := set.Disable(); err != nil || len(left()) != 0 {
		t.Fatalf("%v are left: %v", left(), err)
	}
}

// An exchange may succeed for one address family only, and the same may happen when
// it is undone. Each family must keep the deadlines of the content that it really
// has, and the former content must come back without additions.
func TestRealRoutingPartialExchange(t *testing.T) {
	v4, v6 := netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("2001:db8::1/128")
	now := time.Now()
	long, short := now.Add(120*time.Second), now.Add(10*time.Second)
	type entries = map[netip.Prefix]time.Time
	failures := map[string]string{} // kernel set: the exchanges that fail, one digit each
	var exchanges map[string]int
	for _, test := range []struct {
		name            string
		replace, recall string // which exchanges of each family fail
		keep            bool
		intact          bool
		replaced        entries // after Replace
		recalled        entries // after the first Recall, if that fails
	}{
		{"undone", "/1", "", true, true, entries{v4: long, v6: long}, nil},
		{"not undone", "2/1", "", true, false, entries{v4: short, v6: long}, nil},
		{"not undone twice", "23/1", "", true, false, entries{v4: short, v6: long}, entries{v4: short, v6: long}},
		{"not undone, nothing kept", "2/1", "", false, false, entries{v4: short, v6: long}, nil},
		{"recalled at once", "/", "", true, true, entries{v4: short, v6: short}, nil},
		{"IPv4 recalled later", "2/", "", true, true, entries{v4: short, v6: short}, entries{v4: short, v6: long}},
		{"IPv6 recalled later", "/2", "", true, true, entries{v4: short, v6: short}, entries{v4: long, v6: short}},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			nh := &Helper{IpsetPrefix: "pe_"}
			nh.IPTables4 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))
			nh.IPTables6 = iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv6))
			set := nh.IPSet("x")
			check(set.Enable())
			defer set.Disable()
			check(set.link())
			check(errors.Join(set.Add(v4, long), set.Add(v6, long)))
			has := func(want entries) {
				t.Helper()
				got, err := set.List()
				check(err)
				if !maps.EqualFunc(got, want, time.Time.Equal) {
					t.Fatalf("the set reports %v, want %v", got, want)
				}
				for _, name := range []string{"pe_x_4", "pe_x_6"} { // It must be true.
					list, err := netlink.IpsetList(name)
					check(err)
					addr, _ := netip.AddrFromSlice(list.Entries[0].IP)
					left := time.Until(want[netip.PrefixFrom(addr, addr.BitLen())])
					if real := time.Duration(*list.Entries[0].Timeout) * time.Second; real < left-time.Second || real > left+time.Second {
						t.Fatalf("%s has %s for %s, want %s", name, addr, real, left)
					}
				}
			}
			failures["pe_x_4"], failures["pe_x_6"], _ = strings.Cut(test.replace, "/")
			exchanges = map[string]int{}
			noAdditions := false
			defer FakeIPSetErrors(nil)
			FakeIPSetErrors(func(name string, added net.IP) error {
				live, exchange := strings.CutPrefix(name, "exchange ")
				if exchange {
					exchanges[live]++
				}
				if exchange && strings.Contains(failures[live], string(rune('0'+exchanges[live]))) || added != nil && noAdditions {
					return errors.New("injected failure")
				}
				return nil
			})
			former, intact, err := set.Replace(entries{v4: short, v6: short}, test.keep)
			noAdditions = true
			failed := strings.HasSuffix(test.replace, "1")
			if (err != nil) != failed || intact != test.intact || (former != nil) != (test.keep && !maps.Equal(test.replaced, entries{v4: long, v6: long})) {
				t.Fatalf("intact: %t, former: %+v, %v", intact, former, err)
			}
			has(test.replaced)
			if former != nil {
				if test.recalled != nil {
					if set.Recall(former) == nil {
						t.Fatal("test setup: the former content is back")
					}
					has(test.recalled)
				}
				had, err := set.ListFormer(former)
				if err != nil || !maps.EqualFunc(had, entries{v4: long, v6: long}, time.Time.Equal) {
					t.Fatalf("the former content is %v, %v", had, err)
				}
				check(set.Recall(former))
				has(entries{v4: long, v6: long})
			}
			sets, err := listIPSets()
			check(err)
			for _, s := range sets {
				if strings.HasPrefix(s.SetName, "pe_") && s.SetName != "pe_x_4" && s.SetName != "pe_x_6" {
					t.Errorf("%s is left", s.SetName)
				}
			}
		})
	}
}

// Kernels before 4.16 list an entry in its last second as if it had no timeout. It
// must not become permanent when another content takes it over.
func TestRealRoutingLastSecond(t *testing.T) {
	nh := &Helper{IpsetPrefix: "ls_", IPTables4: iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))}
	set := nh.IPSet("x")
	if err := set.Enable(); err != nil {
		t.Fatal(err)
	}
	defer set.Disable()
	temporary, permanent := netip.MustParsePrefix("192.0.2.1/32"), netip.MustParsePrefix("192.0.2.2/32")
	until := time.Now().Add(900 * time.Millisecond)
	if err := errors.Join(set.Add(temporary, until), set.Add(permanent, time.Time{})); err != nil {
		t.Fatal(err)
	}
	ipsetList = func(name string) (*netlink.IPSetResult, error) {
		list, err := netlink.IpsetList(name)
		for i := range list.Entries {
			list.Entries[i].Timeout = new(uint32)
		}
		return list, err
	}
	defer FakeIPSetErrors(nil)
	list, err := set.List()
	if err != nil || !maps.EqualFunc(list, map[netip.Prefix]time.Time{temporary: until, permanent: {}}, time.Time.Equal) {
		t.Fatalf("%v, %v", list, err)
	}
}

// The set knows without asking the kernel until when it has an address. That must
// be true after each change.
func TestRealRoutingKnownDeadlines(t *testing.T) {
	t.Run("IPv4", func(t *testing.T) { testKnownDeadlines(t, "192.0.2.1", "192.0.2.128", 25) })
	t.Run("IPv6", func(t *testing.T) { testKnownDeadlines(t, "2001:db8::1", "2001:db8:0:1::", 64) })
}

// testKnownDeadlines uses an address and one that is not in the same subnet.
func testKnownDeadlines(t *testing.T, address, outside string, bits int) {
	nh := &Helper{
		IpsetPrefix: "kd_",
		IPTables4:   iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4)),
		IPTables6:   iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv6)),
	}
	set := nh.IPSet("x")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(set.Enable())
	defer set.Disable()
	addr := netip.MustParseAddr(address)
	prefix := netip.PrefixFrom(addr, addr.BitLen())
	soon, late := time.Now().Add(time.Minute), time.Now().Add(time.Hour)
	add := func(until, want time.Time) {
		t.Helper()
		check(set.Add(prefix, until))
		if list, err := set.List(); err != nil || len(list) != 1 || !list[prefix].Equal(want) {
			t.Fatalf("%v, %v, want the address until %v", list, err, want)
		}
	}
	add(soon, soon)
	replace := func() error {
		_, _, err := set.Replace(nil, false)
		return err
	}
	for i, empty := range []func() error{
		func() error { return set.Del(prefix) },
		set.Flush,
		replace, // directly
		set.link,
		replace, // by an exchange
	} {
		if i == 3 {
			check(empty())
			continue
		}
		add(late, late)
		add(soon, late) // An earlier answer lasts longer.
		check(empty())
		if list, err := set.List(); err != nil || len(list) != 0 {
			t.Fatalf("change %d: %v, %v", i, list, err)
		}
		add(soon, soon)
	}
	add(time.Time{}, time.Time{})

	// Nothing limits an entry without a deadline, whichever content it is in.
	add(soon, time.Time{})
	former, _, err := set.Replace(map[netip.Prefix]time.Time{prefix: soon}, true)
	check(err)
	add(soon, soon)
	check(set.Recall(former))
	add(late, time.Time{})
	if !set.Keeps(addr, time.Time{}) {
		t.Fatal("the set does not know that it keeps the address")
	}
	check(set.Flush())
	add(soon, soon)

	// A subnet may keep an address longer than its own entry does.
	if set.Keeps(addr, late) || !set.Keeps(addr, soon) {
		t.Fatal("the set does not know until when it keeps the address")
	}
	subnet, _ := addr.Prefix(bits)
	check(set.Add(subnet, time.Time{}))
	if !set.Keeps(addr, late) || !set.Keeps(addr, time.Time{}) || set.Keeps(netip.MustParseAddr(outside), soon) {
		t.Fatal("the set does not know what its subnet keeps")
	}

	// It does not ask the kernel about prefix lengths that it does not have.
	asked := 0
	ipsetTest = func(name string, entry *netlink.IPSetEntry) (bool, error) {
		asked++
		return netlink.IpsetTest(name, entry)
	}
	defer func() { ipsetTest = netlink.IpsetTest }()
	if !set.Keeps(addr, late) || asked != 2 {
		t.Fatalf("%d requests for one prefix length", asked)
	}
}
