package netfilterTools

import (
	"net/netip"
	"testing"
	"time"
)

func TestIPSetFamilySelection(t *testing.T) {
	set := &IPSet{ipsetName: "mt_x", families: []ipsetFamily{ipsetIPv4, ipsetIPv6}}
	for prefix, want := range map[string]string{
		"192.0.2.0/24":         "mt_x_4",
		"2001:db8::1/128":      "mt_x_6",
		"::ffff:192.0.2.1/128": "mt_x_6",
	} {
		if got, _ := set.place(*set.familyOf(netip.MustParsePrefix(prefix)), nil); got != want {
			t.Errorf("%s: set %q, want %q", prefix, got, want)
		}
	}
}

func TestIPSetTimeoutNeverTurnsPermanent(t *testing.T) {
	now := time.Now()
	for left, want := range map[time.Duration]uint32{
		-2 * time.Second: 1, 0: 1, 1: 1, time.Second: 1, time.Second + 1: 2, 2147483 * time.Second: 2147483,
	} {
		if got := ipsetTimeout(now.Add(left), now); got != want {
			t.Errorf("timeout for %v = %d, want %d", left, got, want)
		}
	}
	if got := ipsetTimeout(time.Time{}, now); got != 0 {
		t.Errorf("a permanent entry gets a timeout of %d", got)
	}
}

func TestIPSetEntryKeepsAddressLength(t *testing.T) {
	for prefix, length := range map[string]int{
		"192.0.2.0/24":         4,
		"2001:db8::/32":        16,
		"::ffff:192.0.2.1/128": 16,
	} {
		entry := ipsetEntry(netip.MustParsePrefix(prefix), nil)
		if len(entry.IP) != length || int(entry.CIDR) != netip.MustParsePrefix(prefix).Bits() {
			t.Errorf("%s: entry %v/%d", prefix, entry.IP, entry.CIDR)
		}
	}
}
