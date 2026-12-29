//go:build integration && linux

package magitrickle

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/netfilterTools"
)

// The kernel may stop taking addresses at any moment of an edit and for as long
// as it wants. The rollback must do without new ones: every address goes on
// taking its old route, and no set has to wait for recovery.
func TestRealRuleSetSyncUndoWithoutAdditions(t *testing.T) {
	addVPNs(t)
	const vpn1, vpn2, direct = "mt-vpn1", "mt-vpn2", netfilterTools.Direct
	const a1, a2, a3, a4 = "198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4"
	type groups = []*models.Group
	const site = "site.example" // leads to a4
	routeOf := func(sets groups, addr string) string {
		var subnets groups
		for _, g := range sets {
			if g.Rules[0].Rule == site {
				named := *subnetGroup(g.ID[0], g.Interface, a4)
				named.Enable = g.Enable
				g = &named
			}
			subnets = append(subnets, g)
		}
		return wantedRoute(subnets, addr)
	}
	off := func(g *models.Group) *models.Group {
		return &models.Group{ID: g.ID, Interface: g.Interface, Rules: g.Rules}
	}
	for _, test := range []struct {
		name          string
		before, after groups
		groupsOnly    bool
	}{
		{"one set", groups{subnetGroup(1, vpn1, a1)}, groups{subnetGroup(1, vpn1, a2, a3)}, false},
		{"two sets", groups{subnetGroup(1, vpn1, a1), subnetGroup(2, vpn2, a2)}, groups{subnetGroup(1, vpn1, a3), subnetGroup(2, vpn2, a4)}, false},
		{"exchange", groups{subnetGroup(1, vpn1, a1, a3), subnetGroup(2, vpn2, a2)}, groups{subnetGroup(1, vpn1, a2), subnetGroup(2, vpn2, a1, a4)}, false},
		{"only fewer", groups{subnetGroup(1, vpn1, a1, a2), subnetGroup(2, vpn2, a3, a4)}, groups{subnetGroup(1, vpn1, a1), subnetGroup(2, vpn2, a4)}, false},
		{"names", groups{nameGroup(1, vpn1, site), subnetGroup(2, vpn2, a2)}, groups{subnetGroup(1, vpn1, a1), subnetGroup(2, vpn2, a3)}, false},
		{"subnet to name", groups{subnetGroup(1, vpn1, a4), subnetGroup(2, vpn2, a2)}, groups{nameGroup(1, vpn1, site), subnetGroup(2, vpn2, a3)}, false},
		{"remove", groups{subnetGroup(1, vpn1, a1), subnetGroup(2, vpn2, a2, a3)}, groups{subnetGroup(2, vpn2, a3)}, false},
		{"disable", groups{subnetGroup(1, vpn1, a1), subnetGroup(2, vpn2, a2, a3)}, groups{off(subnetGroup(1, vpn1, a1)), subnetGroup(2, vpn2, a3)}, false},
		{"reorder", groups{subnetGroup(1, vpn1, a1, a2), subnetGroup(2, vpn2, a2, a3)}, groups{subnetGroup(2, vpn2, a2, a4), subnetGroup(1, vpn1, a2, a3)}, false},
		{"add", groups{subnetGroup(1, vpn1, a1)}, groups{subnetGroup(1, vpn1, a2), subnetGroup(2, vpn2, a1)}, false},
		{"to direct", groups{subnetGroup(1, vpn1, a1), subnetGroup(2, vpn2, a2)}, groups{subnetGroup(1, direct, a1, a3), subnetGroup(2, vpn2, a4)}, true},
		{"from direct", groups{subnetGroup(1, direct, a1), subnetGroup(2, vpn2, a2)}, groups{subnetGroup(1, vpn1, a1, a3), subnetGroup(2, vpn2, a4)}, true},
		{"beside direct", groups{subnetGroup(1, direct, a1), subnetGroup(2, vpn2, a1, a2)}, groups{subnetGroup(1, direct, a2), subnetGroup(2, vpn2, a1, a3)}, true},
	} {
		for _, subscriptions := range []bool{false, true} {
			if subscriptions && test.groupsOnly {
				continue
			}
			t.Run(fmt.Sprintf("%s/subscriptions=%t", test.name, subscriptions), func(t *testing.T) {
				t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
				refusals := 0
				for from := 1; from == 1 || refusals != 0; from++ {
					a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
					a.recordsCache.AddAddress(site, net.ParseIP(a4).To4(), 1000)
					if err := replaceSets(a, subscriptions, test.before...); err != nil {
						t.Fatal(err)
					}
					check := func(moment string, routes ...groups) {
						t.Helper()
						for _, addr := range []string{a1, a2, a3, a4} {
							var want []string
							if len(test.before) > 1 || len(test.after) > 1 {
								want = append(want, "nowhere")
							} // A single set need not hold its traffic.
							for _, sets := range routes {
								want = append(want, routeOf(sets, addr))
							}
							if route := firewalls[0].route(t, addr); !slices.Contains(want, route) {
								t.Fatalf("refused from addition %d on: %s goes to %s %s, want %v", from, addr, route, moment, want)
							}
						}
					}
					additions := 0
					refusals = 0
					netfilterTools.FakeIPSetErrors(func(_ string, added net.IP) error {
						check("during the edit", test.before, test.after)
						if added == nil {
							return nil
						}
						if additions++; additions < from {
							return nil
						}
						refusals++
						return errors.New("injected refusal")
					})
					err := replaceSets(a, subscriptions, test.after...)
					if (err != nil) != (refusals != 0) {
						t.Fatalf("%d additions refused: %v", refusals, err)
					}
					result := test.after
					if err != nil {
						result = test.before
					}
					for _, addr := range []string{a1, a2, a3, a4} {
						if route, want := firewalls[0].route(t, addr), routeOf(result, addr); route != want {
							t.Fatalf("refused from addition %d on: %s goes to %s in the end, want %s", from, addr, route, want)
						}
					}
					if status := a.RoutingStatus(); len(status) != 0 {
						t.Fatalf("sets wait although they are complete: %+v", status)
					}
					netfilterTools.FakeIPSetErrors(nil)
					if err := errors.Join(replaceSets(a, subscriptions, test.after...), replaceSets(a, subscriptions), checkLeftovers(a)); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

// A reload changes the subscriptions first. If it fails at the groups, the
// subscriptions return without being filled again, also a removed one.
func TestRealRuleSetSyncReloadWithoutAdditions(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
	a.ready.Store(true)
	kept, removed := subnetGroup(5, "mt-vpn2", "198.51.100.1"), subnetGroup(6, "mt-vpn1", "198.51.100.2")
	group := subnetGroup(1, "mt-vpn1", "198.51.100.3")
	if err := errors.Join(replaceSets(a, true, kept, removed), a.ReplaceGroups([]*models.Group{group})); err != nil {
		t.Fatal(err)
	}
	next := &App{config: a.config, subscriptions: []*models.Subscription{{ID: kept.ID, Interface: "mt-vpn2", Enable: true, Rules: []*models.SubscriptionRule{
		{ID: intID.ID{7}, Type: models.RuleTypeSubnet, Rule: "198.51.100.4/32", Enable: true},
	}}}}
	if err := next.ReplaceGroups([]*models.Group{subnetGroup(1, "mt-vpn1", "198.51.100.5")}); err != nil {
		t.Fatal(err)
	}
	path := t.TempDir() + "/config.yaml"
	if err := next.saveConfig(path); err != nil {
		t.Fatal(err)
	}
	refuse := false
	netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
		refuse = refuse || set == "rb_"+group.ID.String()+"_t4"
		if refuse && added != nil {
			return errors.New("injected refusal")
		}
		return nil
	})
	if a.loadConfig(path) == nil || !refuse {
		t.Fatal("test setup: the reload did not fail at the groups")
	}
	for addr, want := range map[string]string{"198.51.100.1": "mt-vpn2", "198.51.100.2": "mt-vpn1", "198.51.100.3": "mt-vpn1", "198.51.100.4": "wan"} {
		if route := firewalls[0].route(t, addr); route != want {
			t.Errorf("%s goes to %s after a failed reload, want %s", addr, route, want)
		}
	}
	if status := a.RoutingStatus(); len(status) != 0 || t.Failed() {
		t.Fatalf("sets wait although they are complete: %+v", status)
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.loadConfig(path), replaceSets(a, true), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// A blackhole that waits for recovery may learn an address that another set
// routes. A client may already know it by another name, so it has to be blocked
// before the next retry.
func TestRealRuleSetSyncBlackholeLearnsAddress(t *testing.T) {
	addVPNs(t)
	const addr, own = "198.51.100.1", "198.51.100.2"
	ip := net.ParseIP(addr).To4()
	for _, test := range []struct {
		name          string
		iface         string // of the group that waits
		subscriptions bool   // the list of the set that routes the address
		after         bool   // that set decides before the other one
		kept          bool   // the group that waits has the address, but for 100 seconds only
		ttl           uint32 // of the answer
		unordered     bool   // the kernel may have the sets in another order
		waiting       int
		want          string
	}{
		{"group", netfilterTools.Blackhole, false, false, false, 1000, false, 2, "nowhere"},
		{"subscription", netfilterTools.Blackhole, true, false, false, 1000, false, 2, "nowhere"},
		{"group after it", netfilterTools.Blackhole, false, true, false, 1000, false, 1, "mt-vpn2"},
		{"other VPN", "mt-vpn1", false, false, false, 1000, false, 1, "mt-vpn2"},
		{"for too short a time", netfilterTools.Blackhole, true, false, true, 1000, false, 2, "nowhere"},
		{"long enough", netfilterTools.Blackhole, true, false, true, 50, false, 1, "nowhere"},
		{"in an uncertain order", netfilterTools.Blackhole, true, false, true, 50, true, 2, "nowhere"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			lacking, holding := nameGroup(9, test.iface, "blocked.example"), subnetGroup(1, "mt-vpn2", addr, own)
			unrelated := subnetGroup(3, "mt-vpn2", "198.51.100.3")
			sets := []*models.Group{unrelated, lacking}
			var err error
			switch {
			case test.subscriptions:
				err = replaceSets(a, true, holding)
			case test.after:
				sets = append(sets, holding)
			default:
				sets = slices.Insert(sets, 0, holding)
			}
			if err := errors.Join(err, a.ReplaceGroups(sets)); err != nil {
				t.Fatal(err)
			}
			var kept []string
			if test.kept {
				kept = []string{addr}
			}
			a.userRuleSets[slices.Index(sets, lacking)].lose(t, kept...)
			a.routingOrderPending.Store(test.unordered)
			check := func(waiting int, want string) {
				t.Helper()
				held := want
				if waiting == 1 {
					held = "mt-vpn2" // Only what the waiting group has is blocked.
				}
				for addr, want := range map[string]string{addr: want, own: held, "198.51.100.3": "mt-vpn2"} {
					if route := firewalls[0].route(t, addr); route != want {
						t.Fatalf("%s goes to %s, want %s", addr, route, want)
					}
				}
				if status := a.RoutingStatus(); len(status) != waiting {
					t.Fatalf("%d sets wait, want %d: %+v", len(status), waiting, status)
				}
			}
			ask := func(name string, ip net.IP) error {
				a.recordsCache.AddAddress(name, ip, test.ttl)
				return a.routeDNSAddress([]string{name}, ip, test.ttl)
			}
			if err := ask("blocked.example", net.IPv4(198, 51, 100, 9).To4()); err == nil {
				t.Fatal("test setup: the group answers DNS")
			}
			if !test.kept {
				check(1, "mt-vpn2") // Nobody routes that address.
			}
			if err := ask("blocked.example", ip); err == nil {
				t.Fatal("test setup: the group answers DNS")
			}
			check(test.waiting, test.want)
			netfilterTools.FakeIPSetErrors(nil)
			if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			for addr, want := range map[string]string{addr: test.want, own: "mt-vpn2"} {
				if test.want == "mt-vpn2" && !test.after {
					want = "mt-vpn2"
					if addr != own {
						want = "mt-vpn1" // The other VPN decides again.
					}
				}
				if route := firewalls[0].route(t, addr); route != want {
					t.Fatalf("%s goes to %s after the recovery, want %s", addr, route, want)
				}
			}
			if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The kernel may refuse an address to a blackhole that is healthy otherwise. Until
// it has the address, no VPN set may route it, whether that set had it before, gets
// it from the same answer or from another one at the same time.
func TestRealRuleSetSyncBlackholeRefusesAddress(t *testing.T) {
	addVPNs(t)
	const addr, site, other = "198.51.100.1", "blocked.example", "other.example"
	ip := net.ParseIP(addr).To4()
	for _, test := range []struct {
		name          string
		vpn           *models.Group
		subscriptions bool // the list of the VPN set
		meanwhile     bool // the blackhole waits already and learns the address during the answer
		waiting       int
		want          string
	}{
		{"had it before", subnetGroup(1, "mt-vpn2", addr), true, false, 2, "nowhere"},
		{"got it just now", nameGroup(1, "mt-vpn2", site), false, false, 2, "nowhere"},
		{"would get it next", nameGroup(1, "mt-vpn2", site), true, false, 1, "wan"},
		{"gets it meanwhile", nameGroup(1, "mt-vpn2", other), true, true, 2, "nowhere"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			blackhole := nameGroup(9, netfilterTools.Blackhole, site)
			groups := []*models.Group{blackhole}
			var err error
			if test.subscriptions {
				err = replaceSets(a, true, test.vpn)
			} else {
				groups = []*models.Group{test.vpn, blackhole}
			}
			if err := errors.Join(err, a.ReplaceGroups(groups)); err != nil {
				t.Fatal(err)
			}
			set := a.userRuleSets[slices.Index(groups, blackhole)]
			name := site
			if test.meanwhile {
				name = other
				set.lose(t)
			}
			t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
			netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
				if added != nil && strings.Contains(name, "_"+set.RuntimeKey()+"_") {
					return errors.New("injected refusal")
				}
				if test.meanwhile && added.Equal(ip) {
					a.recordsCache.AddAddress(site, ip, 1000)
					set.learn([]string{site}, netip.AddrFrom4([4]byte(ip)), 1000)
				}
				return nil
			})
			a.recordsCache.AddAddress(name, ip, 1000)
			if a.routeDNSAddress([]string{name}, ip, 1000) == nil {
				t.Fatal("DNS returned an address that is not blocked")
			}
			if route := firewalls[0].route(t, addr); route != test.want {
				t.Fatalf("the address goes to %s, want %s", route, test.want)
			}
			if status := a.RoutingStatus(); len(status) != test.waiting {
				t.Fatalf("%d sets wait, want %d: %+v", len(status), test.waiting, status)
			}
			if a.routeDNSAddress([]string{"unrelated.example"}, ip, 1000) == nil {
				t.Fatal("DNS returned the address for another name")
			}
			netfilterTools.FakeIPSetErrors(nil)
			if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			if route := firewalls[0].route(t, addr); route != "nowhere" || len(a.RoutingStatus()) != 0 {
				t.Fatalf("after the recovery the address goes to %s, %+v", route, a.RoutingStatus())
			}
			if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A VPN set that lacks a refused address goes on working, and a blackhole takes
// an address even if DNS has to refuse it because of another set.
func TestRealRuleSetSyncRefusalOfOneAddress(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr, own, site = "198.51.100.1", "198.51.100.2", "site.example"
	ip := net.ParseIP(addr).To4()
	a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
	vpn := nameGroup(1, "mt-vpn1", site)
	vpn.Rules = append(vpn.Rules, subnetGroup(2, "", own).Rules...)
	if err := errors.Join(replaceSets(a, true, subnetGroup(5, "mt-vpn2", addr)), a.ReplaceGroups([]*models.Group{vpn})); err != nil {
		t.Fatal(err)
	}
	ask := func() error {
		a.recordsCache.AddAddress(site, ip, 1000)
		return a.routeDNSAddress([]string{site}, ip, 1000)
	}
	check := func(want string, waiting int) {
		t.Helper()
		if route, status := firewalls[0].route(t, addr), a.RoutingStatus(); route != want || len(status) != waiting {
			t.Fatalf("the address goes to %s, want %s; %d sets wait, want %d: %+v", route, want, len(status), waiting, status)
		}
	}
	netfilterTools.FakeIPSetErrors(func(string, net.IP) error { return errors.New("injected refusal") })
	if ask() == nil {
		t.Fatal("DNS returned an address that is not routed")
	}
	check("mt-vpn2", 0)
	netfilterTools.FakeIPSetErrors(nil)

	waiting := subnetGroup(3, "mt-vpn1", addr)
	if err := a.ReplaceGroups([]*models.Group{waiting, nameGroup(1, netfilterTools.Blackhole, "other.example")}); err != nil {
		t.Fatal(err)
	}
	a.userRuleSets[0].lose(t)
	a.recordsCache.AddAddress("other.example", ip, 1000)
	if a.routeDNSAddress([]string{"other.example"}, ip, 1000) == nil {
		t.Fatal("DNS returned an address that a waiting set lacks")
	}
	check("nowhere", 1)
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// DNS may bring an address while an edit runs. If the edit fails, the rollback
// must not forget it, although the former ipset does not have it. Even if the
// kernel takes no address from then on, those that the set had do not go to WAN.
func TestRealRuleSetSyncUndoLearnsAddress(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const site, known, learned, extra = "site.example", "198.51.100.1", "198.51.100.2", "198.51.100.9"
	set := nameGroup(1, "mt-vpn1", site)
	off := *set
	off.Enable = false
	more := *set
	more.Rules = append(slices.Clone(set.Rules), subnetGroup(7, "", "198.51.100.3").Rules...)
	for name, after := range map[string]*models.Group{
		"to direct": subnetGroup(1, netfilterTools.Direct, "198.51.100.3"),
		"other VPN": subnetGroup(1, "mt-vpn2", "198.51.100.3"),
		"disable":   &off,
		"add":       &more,
	} {
		for i := range 6 {
			refuse := i%2 != 0
			state := []string{"complete", "incomplete", "with another address"}[i/2]
			t.Run(fmt.Sprintf("%s/%s/refuse=%t", name, state, refuse), func(t *testing.T) {
				failed := true
				for from := 1; failed; from++ {
					failed = false
					answered := false // DNS has returned the address during the edit
					var a *App
					step, refusing := 1<<30, false
					fails := func(mayAnswer bool) bool {
						if step++; step != from {
							return refusing && step > from
						}
						failed = true
						a.recordsCache.AddAddress(site, net.ParseIP(learned).To4(), 1000)
						if g := a.userRuleSets[0]; mayAnswer && g.model.Load().domains.Matches([]string{site}) {
							step = 1 << 30
							answered = g.addSubnet(netip.MustParsePrefix(learned+"/32"), new(uint32(1000))) == nil
							step = from
						}
						refusing = refuse
						return true
					}
					a, firewalls := newStrictApp(t, func() (bool, bool) {
						wasRefusing := refusing
						return fails(true) && !wasRefusing, false
					})
					netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
						if added != nil && fails(strings.Contains(name, "_02000000_")) { // The other set is not locked.
							return errors.New("injected refusal")
						}
						return nil
					})
					a.recordsCache.AddAddress(site, net.ParseIP(known).To4(), 1000)
					other := subnetGroup(2, "mt-vpn2", "198.51.100.4", "198.51.100.5")
					if err := a.ReplaceGroups([]*models.Group{set, other}); err != nil {
						t.Fatal(err)
					}
					if g := a.userRuleSets[0]; state != "complete" { // An earlier edit has failed.
						g.suspendAfter(errors.New("the set waits"))
						if state == "incomplete" {
							g.content = nil
						} else {
							if err := g.ipset.Add(netip.MustParsePrefix(extra+"/32"), nil); err != nil {
								t.Fatal(err)
							}
							g.extra = true
						}
					}
					step = 0
					err := a.ReplaceGroups([]*models.Group{after, subnetGroup(2, "mt-vpn2", "198.51.100.5")})
					if (err != nil) != failed {
						t.Fatalf("step %d fails: %t, the edit: %v", from, failed, err)
					}
					if !failed {
						step = 1 << 30
					}
					for _, addr := range []string{known, learned} {
						if route := firewalls[0].route(t, addr); failed && route != "mt-vpn1" && (route != "nowhere" || !refuse) && (addr == known || answered) {
							t.Fatalf("step %d fails: %s goes to %s", from, addr, route)
						}
					}
					// An answer that has been waiting for the end of the edit.
					if err := a.routeDNSAddress([]string{site}, net.ParseIP(learned).To4(), 1000); failed && (err == nil) != (firewalls[0].route(t, learned) == "mt-vpn1") {
						t.Fatalf("step %d fails: DNS returns %v for %s, which goes to %s", from, err, learned, firewalls[0].route(t, learned))
					}
					netfilterTools.FakeIPSetErrors(nil)
					step = 1 << 30
					if refuse && failed {
						if err := errors.Join(a.retryRoutingRestores(time.Now().Add(time.Hour)), a.routeDNSAddress([]string{site}, net.ParseIP(learned).To4(), 1000)); err != nil {
							t.Fatal(err)
						}
					}
					for addr, want := range map[string]string{known: "mt-vpn1", learned: "mt-vpn1", "198.51.100.4": "mt-vpn2", "198.51.100.3": "wan", "198.51.100.5": "mt-vpn2", extra: "wan"} {
						if route := firewalls[0].route(t, addr); failed && route != want {
							t.Fatalf("step %d fails: %s goes to %s in the end, want %s", from, addr, route, want)
						}
					}
					if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil || len(a.RoutingStatus()) != 0 {
						t.Fatalf("step %d fails: %v, %+v", from, err, a.RoutingStatus())
					}
				}
			})
		}
	}
}

// The kernel may still take no addresses when a set is restored that has all of
// them already.
func TestRealRuleSetSyncRestoreWithoutAdditions(t *testing.T) {
	addVPNs(t)
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	a.recordsCache.AddAddress("site.example", net.ParseIP("198.51.100.1").To4(), 100) // as lose keeps it
	if err := a.ReplaceGroups([]*models.Group{nameGroup(1, "mt-vpn1", "site.example")}); err != nil {
		t.Fatal(err)
	}
	a.userRuleSets[0].lose(t, "198.51.100.1")
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
		t.Fatalf("%v, %+v", err, a.RoutingStatus())
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}
