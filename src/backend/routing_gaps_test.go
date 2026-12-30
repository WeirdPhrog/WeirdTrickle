package magitrickle

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"testing"
	"time"

	"magitrickle/groups"
	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"
)

func TestWantedAddresses(t *testing.T) {
	inAnHour := time.Now().Add(time.Hour)
	w := newWantedAddresses(nil, addresses{
		netip.MustParsePrefix("192.0.2.0/24"):         {},
		netip.MustParsePrefix("198.51.100.1/32"):      inAnHour,
		netip.MustParsePrefix("2001:db8::/32"):        {},
		netip.MustParsePrefix("2001:db8:ffff::1/128"): inAnHour,
	})
	check := func(addr string, want bool) {
		t.Helper()
		if got := w.contain(netip.MustParseAddr(addr)); got != want {
			t.Errorf("%s: %t, want %t", addr, got, want)
		}
	}
	check("192.0.2.77", true)
	check("192.0.3.1", false)
	check("198.51.100.1", true)
	check("198.51.100.2", false)
	check("2001:db8:1::1", true)
	check("2001:db9::1", false)

	learned := netip.MustParsePrefix("203.0.113.1/32")
	w.add(learned, time.Now().Add(-time.Second))
	check("203.0.113.1", false)
	w.add(learned, time.Now().Add(time.Hour))
	w.add(learned, time.Now().Add(-time.Second)) // A shorter time changes nothing.
	check("203.0.113.1", true)
	w.add(learned, time.Time{})
	w.add(learned, time.Now().Add(-time.Second))
	check("203.0.113.1", true)

	single := newWantedAddresses(nil, nil)
	single.add(learned, time.Now().Add(time.Hour)) // The first one of this length.
	if !single.contain(learned.Addr()) || single.contain(netip.MustParseAddr("203.0.113.2")) {
		t.Error("a learned address does not count")
	}
}

// A subnet has its addresses for as long as it stays, but an entry for the subnet
// needs all of it.
func TestAddressesInSubnets(t *testing.T) {
	soon, later := time.Now().Add(time.Hour), time.Now().Add(2*time.Hour)
	a := addresses{
		netip.MustParsePrefix("192.0.2.0/24"):    {},
		netip.MustParsePrefix("198.51.100.0/25"): soon,
		netip.MustParsePrefix("198.51.100.1/32"): soon,
		netip.MustParsePrefix("2001:db8::/32"):   {},
		netip.MustParsePrefix("0.0.0.0/3"):       {},
	}
	keep := a.keeper()
	for _, test := range []struct {
		prefix string
		until  time.Time
		want   bool
	}{
		{"192.0.2.0/24", time.Time{}, true},
		{"192.0.2.9/32", time.Time{}, true},
		{"192.0.2.9/32", later, true},
		{"192.0.0.0/16", soon, false},
		{"198.51.100.1/32", soon, true},
		{"198.51.100.2/32", soon, true},
		{"198.51.100.2/32", later, false},
		{"198.51.100.2/32", time.Time{}, false},
		{"198.51.100.200/32", soon, false},
		{"31.1.1.1/32", later, true},
		{"32.1.1.1/32", soon, false},
		{"2001:db8:1::1/128", later, true},
		{"2001:db9::1/128", soon, false},
		{"::1/128", soon, false}, // 0.0.0.0/3 is another family.
	} {
		p := netip.MustParsePrefix(test.prefix)
		if keep(p, test.until) != test.want || a.include(addresses{p: test.until}) != test.want {
			t.Errorf("%s until %s: want %t", p, test.until, test.want)
		}
	}
	// The kernel gets entries of its own for the addresses of domains, because the
	// subnet may be removed first.
	if a.extend(netip.MustParsePrefix("192.0.2.9/32"), soon); len(a) != 6 {
		t.Error("an address in a subnet is left out")
	}
}

// Rules for a family that is switched off must not make a set look incomplete.
func TestEntriesOfAvailableFamilies(t *testing.T) {
	working := &iptables.IPTables{}
	for _, test := range []struct {
		helper *netfilterTools.Helper
		want   []string
	}{
		{&netfilterTools.Helper{IPTables4: working}, []string{"192.0.2.0/24", "198.51.100.1/32"}},
		{&netfilterTools.Helper{IPTables6: working}, []string{"2001:db8::/32", "2001:db8:1::1/128"}},
	} {
		a := &App{recordsCache: recordsCache.New(), nfHelper: test.helper}
		a.recordsCache.AddAddress("site.example", net.IPv4(198, 51, 100, 1).To4(), 100)
		a.recordsCache.AddAddress("site.example", net.ParseIP("2001:db8:1::1"), 100)
		g := newRuleSet(groups.BuildRuntimeRuleSet(&models.Group{ID: intID.ID{1}, Interface: "vpn", Enable: true, Rules: []*models.Rule{
			{ID: intID.ID{1}, Type: models.RuleTypeSubnet, Rule: "192.0.2.0/24", Enable: true},
			{ID: intID.ID{2}, Type: models.RuleTypeSubnet6, Rule: "2001:db8::/32", Enable: true},
			{ID: intID.ID{3}, Type: models.RuleTypeDomain, Rule: "site.example", Enable: true},
		}}), a)
		var got []string
		for prefix := range g.entries(g.model.Load()) {
			got = append(got, prefix.String())
		}
		slices.Sort(got)
		slices.Sort(test.want)
		if !slices.Equal(got, test.want) {
			t.Errorf("got %v, want %v", got, test.want)
		}
	}
}

// While a set waits for recovery, DNS needs to know what its rules ask for now:
// also after an edit, and what other answers have brought in the meantime.
func TestWantedAddressesOfWaitingSet(t *testing.T) {
	a := &App{recordsCache: recordsCache.New()}
	group := func(rules ...*models.Rule) *models.Group {
		return &models.Group{ID: intID.ID{1}, Interface: "vpn", Enable: true, Rules: rules}
	}
	subnet := &models.Rule{ID: intID.ID{1}, Type: models.RuleTypeSubnet, Rule: "192.0.2.0/24", Enable: true}
	domain := &models.Rule{ID: intID.ID{2}, Type: models.RuleTypeDomain, Rule: "site.example", Enable: true}
	g := newRuleSet(groups.BuildRuntimeRuleSet(group(subnet, domain)), a)
	check := func(addr string, want bool) {
		t.Helper()
		if got, err := g.covers(netip.MustParseAddr(addr)); got != want || err != nil {
			t.Errorf("%s: %t %v, want %t", addr, got, err, want)
		}
	}
	check("192.0.2.1", false) // It does not wait.
	g.recordRestoreFailure(errors.New("not enough memory"), time.Now())
	check("192.0.2.1", true)
	check("198.51.100.1", false)
	learned, inAnHour := netip.MustParseAddr("198.51.100.1"), time.Now().Add(time.Hour)
	g.learn([]string{"other.example"}, learned, inAnHour)
	check("198.51.100.1", false)
	g.learn([]string{"site.example"}, learned, inAnHour)
	check("198.51.100.1", true)
	if prefix, until, _ := g.wanted(g.restoreState.Load()).find(learned); prefix.Bits() != 32 || !until.Equal(inAnHour) {
		t.Errorf("the set wants %s until %s", prefix, until)
	}
	check("198.51.100.2", false)
	g.storeModel(group(domain))
	check("192.0.2.1", false)
	g.restoreState.Store(nil)
	check("198.51.100.1", false)
}
