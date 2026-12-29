//go:build integration && linux

package netfilterTools

import (
	"net/netip"
	"testing"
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
	addresses := make(map[netip.Prefix]IPSetTimeout, 65537)
	for i := 0; i < 65537; i++ {
		addresses[netip.PrefixFrom(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), 32)] = nil
	}
	if _, _, err := set.Replace(addresses, false); err != nil {
		t.Fatal(err)
	}
	stored, err := set.List()
	if err != nil || len(stored) != len(addresses) {
		t.Fatalf("large subscription truncated: %d/%d: %v", len(stored), len(addresses), err)
	}
	if _, intact, err := set.Replace(map[netip.Prefix]IPSetTimeout{netip.PrefixFrom(netip.AddrFrom4([4]byte{192, 0, 2, 1}), 255): nil}, false); err == nil || !intact {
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
	if _, _, err := set.Replace(map[netip.Prefix]IPSetTimeout{v4: nil, v6: nil}, false); err != nil {
		t.Fatal(err)
	}
	if err := set.Add(v6, nil); err != nil {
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
