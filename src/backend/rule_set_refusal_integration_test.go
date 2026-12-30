//go:build integration && linux

package magitrickle

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"

	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"
)

// The kernel may stop taking addresses at any moment of an edit and for as long
// as it wants. The rollback must do without new ones: every address goes on
// taking its old route, and no set has to wait for recovery. If what the sets had
// cannot be read or brought back at once, a later attempt still can, also after
// more failed edits.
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
			for _, broken := range []string{"", "reading what a set had", "reading", "exchange", "reading, repeatedly", "exchange, repeatedly"} {
				t.Run(fmt.Sprintf("%s/subscriptions=%t/%s", test.name, subscriptions, broken), func(t *testing.T) {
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
								if broken != "" || len(test.before) > 1 || len(test.after) > 1 {
									want = append(want, "nowhere")
								} // A single set need not hold its traffic.
								for _, sets := range routes {
									want = append(want, routeOf(sets, addr))
									if broken != "" { // An exemption may be withdrawn.
										want = append(want, routeOf(slices.DeleteFunc(slices.Clone(sets), func(g *models.Group) bool { return g.Interface == direct }), addr))
									}
								}
								if strings.HasPrefix(broken, "exchange") {
									want = append(want, "wan") // Nothing brings back what is gone.
								}
								if route := firewalls[0].route(t, addr); !slices.Contains(want, route) {
									t.Fatalf("refused from addition %d on: %s goes to %s %s, want %v", from, addr, route, moment, want)
								}
							}
						}
						additions := 0
						refusals = 0
						repaired := broken == ""
						netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
							check("during the edit", test.before, test.after)
							if added == nil {
								exchange := strings.HasPrefix(set, "exchange ")
								if refusals != 0 && !repaired && exchange == strings.HasPrefix(broken, "exchange") && (broken != "reading what a set had" || isSpare(set)) {
									return errors.New("injected failure")
								}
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
						for i := 0; i < 2 && err != nil && strings.HasSuffix(broken, "repeatedly"); i++ {
							err = replaceSets(a, subscriptions, test.after...) // Some of them need no additions.
						}
						result := test.after
						if err != nil {
							result = test.before
							check("after the edit", test.before)
							spares, err := netlink.IpsetListAll()
							if spares = slices.DeleteFunc(spares, func(set netlink.IPSetResult) bool { return !isSpare(set.SetName) }); err != nil || len(spares) > 2*len(ipProtocols())*len(test.before) {
								t.Fatalf("%d spare ipsets are left, %v", len(spares), err)
							}
							repaired = true
							err = a.retryRoutingRestores(time.Now().Add(time.Hour))
							if err != nil { // A VPN group waits until an exemption is back.
								err = a.retryRoutingRestores(time.Now().Add(2 * time.Hour))
							}
							if err != nil {
								t.Fatalf("refused from addition %d on: a set is not restored, although nothing but additions fails: %v", from, err)
							}
							if err := checkLeftovers(a); err != nil && !subscriptions {
								t.Fatal(err)
							}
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
			kept := addresses{}
			if test.kept {
				kept[netip.MustParsePrefix(addr+"/32")] = time.Now().Add(100 * time.Second)
			}
			a.userRuleSets[slices.Index(sets, lacking)].lose(t, kept)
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
				return a.routeDNSAddress([]string{name}, ip, a.recordsCache.AddAddress(name, ip, test.ttl))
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
// it from the same answer or from another one at the same time. Answers for other
// names must not return it from the first refusal on.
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
			refused, unrelated := false, []string{"unrelated.example"}
			netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
				if refused && !a.concernsRouting([]dnsRoute{{names: unrelated, ip: ip}}) {
					t.Error("DNS returns the address for another name after the refusal")
				}
				if added != nil && strings.Contains(name, "_"+set.RuntimeKey()+"_") {
					refused = true
					return errors.New("injected refusal")
				}
				if test.meanwhile && added.Equal(ip) {
					set.learn([]string{site}, netip.AddrFrom4([4]byte(ip)), a.recordsCache.AddAddress(site, ip, 1000))
				}
				return nil
			})
			if a.routeDNSAddress([]string{name}, ip, a.recordsCache.AddAddress(name, ip, 1000)) == nil {
				t.Fatal("DNS returned an address that is not blocked")
			}
			if route := firewalls[0].route(t, addr); route != test.want {
				t.Fatalf("the address goes to %s, want %s", route, test.want)
			}
			if status := a.RoutingStatus(); len(status) != test.waiting {
				t.Fatalf("%d sets wait, want %d: %+v", len(status), test.waiting, status)
			}
			if a.routeDNSAddress(unrelated, ip, time.Now().Add(1000*time.Second)) == nil {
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

// The kernel may also refuse to extend an address that a blackhole has. The address
// must not go to a VPN when the former time is over, long before the next attempt to
// restore the blackhole, nor after that has failed. A VPN set must not wait if the
// blackhole has the address for good, in a subnet.
func TestRealRuleSetSyncBlackholeRefusesExtension(t *testing.T) {
	addVPNs(t)
	const addr, own, site, other = "198.51.100.1", "203.0.113.1", "blocked.example", "other.example"
	ip := net.ParseIP(addr).To4()
	both := nameGroup(9, netfilterTools.Blackhole, site)
	both.Rules = append(both.Rules, &models.Rule{ID: intID.ID{99}, Type: models.RuleTypeSubnet, Rule: "198.51.100.0/24", Enable: true})
	withOwn := nameGroup(1, "mt-vpn2", other)
	withOwn.Rules = append(withOwn.Rules, subnetGroup(2, "", own).Rules...)
	for _, test := range []struct {
		name           string
		vpn, blackhole *models.Group
		ask            string // the name in the last answer
		subscription   bool   // the VPN set
		wait, extended bool   // the blackhole waits before the answer, which extends the address
		waiting        int
	}{
		{"healthy", subnetGroup(1, "mt-vpn2", addr, own), nil, site, true, false, false, 2},
		{"waiting", subnetGroup(1, "mt-vpn2", addr, own), nil, site, false, true, false, 2},
		{"extended", subnetGroup(1, "mt-vpn2", addr, own), nil, site, true, true, true, 1},
		{"VPN gets it meanwhile", withOwn, nil, other, false, false, false, 2},
		{"has it for good", subnetGroup(1, "mt-vpn2", addr, own), both, site, true, false, false, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			blackhole := test.blackhole
			if blackhole == nil {
				blackhole = nameGroup(9, netfilterTools.Blackhole, site)
			}
			groups := []*models.Group{test.vpn, blackhole}
			if test.subscription {
				groups = groups[1:]
				if err := replaceSets(a, true, test.vpn); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.ReplaceGroups(groups); err != nil {
				t.Fatal(err)
			}
			set := a.userRuleSets[len(groups)-1]
			expiry := a.recordsCache.AddAddress(site, ip, 2)
			if err := a.routeDNSAddress([]string{site}, ip, expiry); err != nil {
				t.Fatal(err)
			}
			if test.wait {
				set.locker.Lock()
				set.recordRestoreFailure(errors.New("not enough memory"), time.Now())
				set.locker.Unlock()
			}
			netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
				switch {
				case added == nil:
				case strings.Contains(name, "_"+set.RuntimeKey()+"_"):
					if !test.extended {
						return errors.New("injected refusal")
					}
				case test.ask == other:
					// Another answer brings the address for the blackhole.
					_, _ = set.addDNSAddress([]string{site}, netip.AddrFrom4([4]byte(ip)), a.recordsCache.AddAddress(site, ip, 1000), false)
				}
				return nil
			})
			if a.routeDNSAddress([]string{test.ask}, ip, a.recordsCache.AddAddress(test.ask, ip, 1000)) == nil {
				t.Fatal("DNS returned an address that is not blocked for long enough")
			}
			check := func(waiting int) {
				t.Helper()
				if route, status := firewalls[0].route(t, addr), a.RoutingStatus(); route != "nowhere" || len(status) != waiting {
					t.Fatalf("the address goes to %s, %d sets wait, want %d: %+v", route, len(status), waiting, status)
				}
				if route := firewalls[0].route(t, own); (route == "mt-vpn2") != (waiting < 2) {
					t.Fatalf("another address of the VPN set goes to %s", route)
				}
			}
			check(test.waiting)
			time.Sleep(time.Until(expiry.Add(200 * time.Millisecond)))
			check(test.waiting)
			_ = a.retryRoutingRestores(time.Now().Add(time.Hour))
			if test.waiting == 1 {
				check(0)
			} else {
				check(test.waiting)
			}
			netfilterTools.FakeIPSetErrors(nil)
			if err := a.retryRoutingRestores(time.Now().Add(2 * time.Hour)); err != nil {
				t.Fatal(err)
			}
			check(0)
			if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An address of a domain may also belong to a subnet of the same set. Then the set
// neither loses it with the domain nor has it in excess without the domain.
func TestRealRuleSetSyncAddressInSubnet(t *testing.T) {
	addVPNs(t)
	const addr, site = "198.51.100.1", "site.example"
	ip := net.ParseIP(addr).To4()
	subnet := &models.Group{ID: intID.ID{2}, Interface: "mt-vpn2", Enable: true, Rules: []*models.Rule{
		{ID: intID.ID{98}, Type: models.RuleTypeSubnet, Rule: "198.51.100.0/24", Enable: true},
	}}
	both := *subnet
	both.Rules = slices.Concat(subnet.Rules, nameGroup(2, "", site).Rules)
	setup := func(t *testing.T, groups ...*models.Group) (*App, func(waiting int)) {
		a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
		t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
		if err := a.ReplaceGroups(groups); err != nil {
			t.Fatal(err)
		}
		if err := a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1000)); err != nil {
			t.Fatal(err)
		}
		return a, func(waiting int) {
			t.Helper()
			if route, status := firewalls[0].route(t, addr), a.RoutingStatus(); route != "mt-vpn2" || len(status) != waiting {
				t.Fatalf("the address goes to %s, %d sets wait, want %d: %+v", route, len(status), waiting, status)
			}
		}
	}
	t.Run("edit beside a waiting set", func(t *testing.T) {
		waiting := nameGroup(1, "mt-vpn1", site)
		a, check := setup(t, waiting, &both)
		a.userRuleSets[0].lose(t)
		if err := a.ReplaceGroups([]*models.Group{waiting, subnet}); err != nil {
			t.Fatalf("a harmless edit is rejected: %v", err)
		}
		check(1)
		netfilterTools.FakeIPSetErrors(nil)
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	})
	// An edit may split a subnet as long as the rest still has what a waiting set lacks.
	for _, test := range []struct {
		name         string
		lacks, holds string   // subnets of the waiting set and of the other one
		after        []string // rules of the other one
		want         bool
	}{
		{"half", addr + "/32", "198.51.100.0/24", []string{"198.51.100.0/25"}, true},
		{"other half", addr + "/32", "198.51.100.0/24", []string{"198.51.100.128/25"}, false},
		{"only the address", addr + "/32", "198.51.100.0/24", []string{addr + "/32"}, true},
		{"only its name", addr + "/32", "198.51.100.0/24", []string{site}, false},
		{"half of what it lacks", "198.51.100.0/24", "198.51.100.0/24", []string{"198.51.100.0/25"}, false},
		{"both halves", "198.51.100.0/24", "198.51.100.0/24", []string{"198.51.100.0/25", "198.51.100.128/25"}, true},
		{"enough of a wider one", "198.51.100.0/25", "198.51.100.0/24", []string{"198.51.100.0/26", "198.51.100.64/26"}, true},
	} {
		t.Run("split beside a waiting set/"+test.name, func(t *testing.T) {
			rules := func(id byte, iface string, values ...string) *models.Group {
				g := &models.Group{ID: intID.ID{id}, Interface: iface, Enable: true}
				for i, value := range values {
					rule := &models.Rule{ID: intID.ID{id, byte(i)}, Type: models.RuleTypeSubnet, Rule: value, Enable: true}
					if value == site {
						rule.Type = models.RuleTypeDomain
					}
					g.Rules = append(g.Rules, rule)
				}
				return g
			}
			waiting := rules(1, "mt-vpn1", test.lacks)
			a, check := setup(t, waiting, rules(2, "mt-vpn2", test.holds))
			a.userRuleSets[0].lose(t)
			err := a.ReplaceGroups([]*models.Group{waiting, rules(2, "mt-vpn2", test.after...)})
			if (err == nil) != test.want {
				t.Fatalf("the edit succeeds: %t, want %t: %v", err == nil, test.want, err)
			}
			check(1)
			netfilterTools.FakeIPSetErrors(nil)
			if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
	t.Run("rollback", func(t *testing.T) {
		other := nameGroup(1, "mt-vpn1", "other.example")
		a, check := setup(t, other, subnet)
		failed := false
		netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
			// The sets are filled from the last one to the first. From then on the
			// kernel neither adds nor exchanges anything.
			failed = failed || added != nil && strings.Contains(set, "_"+other.ID.String()+"_")
			if failed && (added != nil || strings.HasPrefix(set, "exchange ")) {
				return errors.New("injected failure")
			}
			return nil
		})
		if a.ReplaceGroups([]*models.Group{subnetGroup(1, "mt-vpn1", "203.0.113.1"), &both}) == nil || !failed {
			t.Fatal("test setup: the edit did not fail")
		}
		check(0)
		netfilterTools.FakeIPSetErrors(nil)
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	})
}

// After an edit, the kernel has the very entries of the rules. Others take memory
// even if a subnet of the set has their addresses anyway, and the time of an entry
// has to be that of its rule. So it is after a failed edit, without new additions. An
// edit does not fail if the kernel refuses them, but the addresses are the same: the
// next one makes up for that.
func TestRealRuleSetSyncExactEntries(t *testing.T) {
	addVPNs(t)
	const addr, site = "198.51.100.1", "site.example"
	ip := net.ParseIP(addr).To4()
	group := func(iface string, rules ...*models.Rule) *models.Group {
		return &models.Group{ID: intID.ID{2}, Interface: iface, Enable: true, Rules: rules}
	}
	subnet := &models.Rule{ID: intID.ID{98}, Type: models.RuleTypeSubnet, Rule: "198.51.100.0/24", Enable: true}
	name, address := nameGroup(2, "", site).Rules[0], subnetGroup(2, "", addr).Rules[0]
	many := []*models.Rule{subnet}
	for i := range 100 {
		many = append(many, subnetGroup(byte(100+i), "", fmt.Sprintf("198.51.100.%d", 100+i)).Rules...)
	}
	for _, test := range []struct {
		name          string
		before, after []*models.Rule
	}{
		{"fewer addresses", many, many[:1]},
		{"more addresses", many[:1], many},
		{"name to address", []*models.Rule{subnet, name}, []*models.Rule{subnet, name, address}},
		{"address to name", []*models.Rule{subnet, name, address}, []*models.Rule{subnet, name}},
	} {
		for i := range 8 {
			subscriptions, alone, iface := i&1 != 0, i&2 != 0, []string{"mt-vpn2", netfilterTools.Blackhole}[i>>2]
			t.Run(fmt.Sprintf("%s/subscriptions=%t/alone=%t/%s", test.name, subscriptions, alone, iface), func(t *testing.T) {
				t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
				a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
				sets := func(rules []*models.Rule, other string) (sets []*models.Group) {
					if !alone {
						sets = append(sets, subnetGroup(1, "mt-vpn1", other))
					}
					return append(sets, group(iface, rules...))
				}
				check := func(rules []*models.Rule) {
					t.Helper()
					all := slices.Concat(a.userRuleSets, a.subscriptionRuleSets)
					g := all[len(all)-1]
					got, err := g.ListSubnets()
					if want := g.entries(newRuleSetModel(group(iface, rules...))); err != nil || !maps.EqualFunc(got, want, time.Time.Equal) {
						t.Fatalf("the kernel has %d entries, want %d or other times: %v", len(got), len(want), err)
					}
					if status := a.RoutingStatus(); len(status) != 0 {
						t.Fatalf("sets wait: %+v", status)
					}
				}
				a.recordsCache.AddAddress(site, ip, 1000)
				if err := replaceSets(a, subscriptions, sets(test.before, "203.0.113.1")...); err != nil {
					t.Fatal(err)
				}
				check(test.before)
				for from := 1; ; from++ {
					additions, refused := 0, false
					netfilterTools.FakeIPSetErrors(func(_ string, added net.IP) error {
						if added != nil {
							additions++
						}
						if added == nil || additions < from {
							return nil
						}
						refused = true
						return errors.New("injected refusal")
					})
					err := replaceSets(a, subscriptions, sets(test.after, "203.0.113.2")...)
					if err != nil && (alone || !refused) { // The other set has to get a new address.
						t.Fatalf("addition %d is refused: %t, %v", from, refused, err)
					}
					if !refused {
						break
					}
					netfilterTools.FakeIPSetErrors(nil)
					if err == nil {
						if err := replaceSets(a, subscriptions, sets(test.before, "203.0.113.1")...); err != nil {
							t.Fatal(err)
						}
					}
					check(test.before)
					if additions > 10 {
						from += 20 // The others are alike.
					}
				}
				check(test.after)
				if err := errors.Join(replaceSets(a, subscriptions), checkLeftovers(a)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// The kernel may keep single addresses instead of their subnet: after an edit for which
// it has refused the new entry, after the rollback of the next one, or in a set that
// waits for recovery. A DNS answer with such an address must not limit its time.
func TestRealRuleSetSyncAddressStaysForGood(t *testing.T) {
	addVPNs(t)
	const addr, site = "198.51.100.9", "site.example"
	ip, prefix := net.ParseIP(addr).To4(), netip.MustParsePrefix(addr+"/32")
	name := nameGroup(2, "", site).Rules[0]
	for i := range 4 {
		subscriptions, iface := i&1 != 0, []string{"mt-vpn2", netfilterTools.Blackhole}[i>>1]
		t.Run(fmt.Sprintf("subscriptions=%t/%s", subscriptions, iface), func(t *testing.T) {
			t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
			group := func(rules ...*models.Rule) *models.Group {
				return &models.Group{ID: intID.ID{2}, Interface: iface, Enable: true, Rules: append(rules, name)}
			}
			single := group(subnetGroup(2, "", "198.51.100.8", addr).Rules...)
			joined := group(&models.Rule{ID: intID.ID{98}, Type: models.RuleTypeSubnet, Rule: "198.51.100.8/31", Enable: true})
			more := group(joined.Rules[0], subnetGroup(3, "", "203.0.113.3").Rules[0])
			other := func(addr string) *models.Group { return subnetGroup(1, "mt-vpn1", addr) }
			route := map[bool]string{false: iface, true: "nowhere"}[iface == netfilterTools.Blackhole]
			setup := func() (*App, *RuleSet, func(moment, route string)) {
				a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
				if err := replaceSets(a, subscriptions, other("203.0.113.1"), single); err != nil {
					t.Fatal(err)
				}
				netfilterTools.FakeIPSetErrors(func(_ string, added net.IP) error {
					if added != nil {
						return errors.New("injected refusal")
					}
					return nil
				})
				if err := replaceSets(a, subscriptions, other("203.0.113.1"), joined); err != nil {
					t.Fatal(err)
				}
				netfilterTools.FakeIPSetErrors(nil)
				g := slices.Concat(a.userRuleSets, a.subscriptionRuleSets)[1]
				return a, g, func(moment, route string) {
					t.Helper()
					_ = a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1))
					entries, err := g.ListSubnets()
					if got := firewalls[0].route(t, addr); err != nil || got != route {
						t.Fatalf("%s the address goes to %s, not to %s: %v", moment, got, route, err)
					}
					if !entries.keeper()(prefix, time.Time{}) {
						t.Fatalf("%s the address stays only until %s", moment, entries[prefix])
					}
				}
			}
			finish := func(a *App) {
				t.Helper()
				if err := errors.Join(replaceSets(a, subscriptions), checkLeftovers(a)); err != nil {
					t.Fatal(err)
				}
			}
			a, g, check := setup()
			check("after the edit", route)
			time.Sleep(2100 * time.Millisecond) // The kernel rounds the second up.
			check("after the time of the answer", route)
			finish(a)

			for from, refused := 1, true; refused; from++ {
				a, _, check = setup()
				additions := 0
				refused = false
				netfilterTools.FakeIPSetErrors(func(_ string, added net.IP) error {
					if added != nil {
						additions++
					}
					if refused = refused || additions == from; refused && added != nil {
						return errors.New("injected refusal")
					}
					return nil
				})
				if err := replaceSets(a, subscriptions, other("203.0.113.2"), more); err != nil && !refused || err == nil && from == 1 {
					t.Fatalf("addition %d is refused: %t, %v", from, refused, err)
				}
				netfilterTools.FakeIPSetErrors(nil)
				check(fmt.Sprintf("after addition %d has failed", from), route)
				finish(a)
			}

			a, g, check = setup()
			g.lose(t, addresses{netip.MustParsePrefix("198.51.100.8/32"): {}, prefix: {}})
			netfilterTools.FakeIPSetErrors(nil)
			check("in a waiting set", "nowhere")
			finish(a)
		})
	}
}

// A set that waits for recovery does not need the very entries of its rules, because
// the kernel may still refuse them. But it gets them as soon as the kernel does not.
func TestRealRuleSetSyncExactEntriesAfterRecovery(t *testing.T) {
	addVPNs(t)
	group := &models.Group{ID: intID.ID{1}, Interface: "mt-vpn1", Enable: true, Rules: []*models.Rule{
		{ID: intID.ID{98}, Type: models.RuleTypeSubnet, Rule: "198.51.100.0/24", Enable: true},
	}}
	for _, refuse := range []bool{false, true} {
		a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
		if err := a.ReplaceGroups([]*models.Group{group}); err != nil {
			t.Fatal(err)
		}
		g := a.userRuleSets[0]
		check := func(want int) {
			t.Helper()
			entries, err := g.ListSubnets()
			if route := firewalls[0].route(t, "198.51.100.1"); err != nil || len(entries) != want || route != "mt-vpn1" || len(a.RoutingStatus()) != 0 {
				t.Fatalf("refuse=%t: %d entries, want %d, %v, route %s, %+v", refuse, len(entries), want, err, route, a.RoutingStatus())
			}
		}
		g.lose(t, addresses{netip.MustParsePrefix("198.51.100.0/24"): {}, netip.MustParsePrefix("198.51.100.1/32"): {}})
		if !refuse {
			netfilterTools.FakeIPSetErrors(nil)
		}
		if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if refuse {
			check(2)
			netfilterTools.FakeIPSetErrors(nil)
			renamed := *group
			renamed.Name = "renamed"
			if err := a.ReplaceGroups([]*models.Group{&renamed}); err != nil {
				t.Fatal(err)
			}
		}
		check(1)
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// The subnet of a blackhole blocks an address even if the kernel has refused an entry
// of its own for good. No VPN set has to wait because of that.
func TestRealRuleSetSyncRefusedAddressInSubnet(t *testing.T) {
	addVPNs(t)
	const addr, own, site = "198.51.100.1", "203.0.113.1", "blocked.example"
	ip := net.ParseIP(addr).To4()
	blackhole := nameGroup(9, netfilterTools.Blackhole, site)
	blackhole.Rules = append(blackhole.Rules, subnetGroup(8, "", addr).Rules...)
	blackhole.Rules = append(blackhole.Rules, &models.Rule{ID: intID.ID{99}, Type: models.RuleTypeSubnet, Rule: "198.51.100.0/24", Enable: true})
	for range 20 { // The order of the subnets is random.
		a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
		if err := a.ReplaceGroups([]*models.Group{subnetGroup(1, "mt-vpn2", addr, own), blackhole}); err != nil {
			t.Fatal(err)
		}
		a.userRuleSets[1].lose(t, addresses{
			netip.MustParsePrefix("198.51.100.0/24"): {},
			netip.MustParsePrefix(addr + "/32"):      time.Now().Add(10 * time.Second),
		})
		if a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1000)) == nil {
			t.Fatal("test setup: the group answers DNS")
		}
		for addr, want := range map[string]string{addr: "nowhere", own: "mt-vpn2"} {
			if route := firewalls[0].route(t, addr); route != want || len(a.RoutingStatus()) != 1 {
				t.Fatalf("%s goes to %s, want %s: %+v", addr, route, want, a.RoutingStatus())
			}
		}
		netfilterTools.FakeIPSetErrors(nil)
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// The kernel may have no room for the former and the new addresses together. Then a
// blackhole recovers only in the last step of a retry. A VPN set that has waited for
// it must not wait for another retry, even if one more set cannot be restored.
func TestRealRuleSetSyncRecoveryInLastStep(t *testing.T) {
	addVPNs(t)
	const addr, own = "198.51.100.1", "203.0.113.1"
	for _, subscription := range []bool{false, true} {
		t.Run(fmt.Sprintf("subscription=%t", subscription), func(t *testing.T) {
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			vpn, failing := subnetGroup(1, "mt-vpn2", addr, own), subnetGroup(8, "mt-vpn1", "203.0.113.8")
			blackhole := subnetGroup(9, netfilterTools.Blackhole, addr)
			groups := []*models.Group{vpn, failing, blackhole}
			if subscription {
				groups = groups[1:]
				if err := replaceSets(a, true, vpn); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.ReplaceGroups(groups); err != nil {
				t.Fatal(err)
			}
			for _, g := range a.userRuleSets[len(groups)-2:] {
				g.lose(t)
			}
			// The VPN set starts to wait later, so its own retry is not due yet.
			a.stateMu.Lock()
			err := a.holdBehindGaps(time.Now().Add(time.Hour))
			a.stateMu.Unlock()
			if status := a.RoutingStatus(); err == nil || len(status) != 3 {
				t.Fatalf("test setup: %d sets wait: %+v", len(status), status)
			}
			refused := 0
			netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
				if added == nil {
					return nil
				}
				if strings.Contains(set, "_"+blackhole.ID.String()+"_") {
					refused++
				}
				if refused == 1 || refused == 2 || strings.Contains(set, "_"+failing.ID.String()+"_") {
					return errors.New("injected refusal")
				}
				return nil
			})
			if a.retryRoutingRestores(time.Now().Add(2*time.Minute)) == nil || refused < 3 {
				t.Fatalf("test setup: %d refusals", refused)
			}
			if status := a.RoutingStatus(); len(status) != 1 || status[0].ID != failing.ID {
				t.Errorf("only group %s has to wait: %+v", failing.ID, status)
			}
			for addr, want := range map[string]string{addr: "nowhere", own: "mt-vpn2"} {
				if route := firewalls[0].route(t, addr); route != want {
					t.Errorf("%s goes to %s, want %s", addr, route, want)
				}
			}
			netfilterTools.FakeIPSetErrors(nil)
			if err := errors.Join(a.ReplaceGroups(nil), replaceSets(a, true), checkLeftovers(a)); err != nil {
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
		return a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1000))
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
	if a.routeDNSAddress([]string{"other.example"}, ip, a.recordsCache.AddAddress("other.example", ip, 1000)) == nil {
		t.Fatal("DNS returned an address that a waiting set lacks")
	}
	check("nowhere", 1)
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// DNS may bring an address while an edit runs, and its answer waits for the end.
// If the edit fails, DNS returns the address only if the restored set routes it.
// Even if the kernel takes no address from then on, those that the set had do not
// go to WAN.
func TestRealRuleSetSyncUndoLearnsAddress(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const site, known, learned, extra = "site.example", "198.51.100.1", "198.51.100.2", "198.51.100.9"
	set := nameGroup(1, "mt-vpn1", site)
	const moved = "198.51.100.4"
	off := *set
	off.Enable = false
	more := *set
	more.Rules = append(slices.Clone(set.Rules), subnetGroup(7, "", "198.51.100.3", moved).Rules...)
	for name, after := range map[string]*models.Group{
		"to direct": subnetGroup(1, netfilterTools.Direct, "198.51.100.3"),
		"other VPN": subnetGroup(1, "mt-vpn2", "198.51.100.3"),
		"disable":   &off,
		"add":       &more,
		"add, last": &more, // Its rollback starts before the other group has the address again.
	} {
		for i := range 6 {
			refuse := i%2 != 0
			state := []string{"complete", "incomplete", "with another address"}[i/2]
			t.Run(fmt.Sprintf("%s/%s/refuse=%t", name, state, refuse), func(t *testing.T) {
				failed := true
				for from := 1; failed; from++ {
					failed = false
					var a *App
					step, refusing := 1<<30, false
					var firewalls []*strictFirewall
					last := strings.HasSuffix(name, "last")
					list := func(set, other *models.Group) []*models.Group {
						if last {
							return []*models.Group{other, set}
						}
						return []*models.Group{set, other}
					}
					edited := func() *RuleSet {
						if last {
							return a.userRuleSets[1]
						}
						return a.userRuleSets[0]
					}
					checkExtra := func() {
						if step >= 1<<30 {
							return
						}
						if route := firewalls[0].route(t, extra); strings.HasPrefix(route, "mt-") {
							t.Errorf("after step %d of %d %s goes to %s, although no group has it", step, from, extra, route)
						}
					}
					fails := func() bool {
						if step < 1<<30 && after == &more && firewalls[0].route(t, moved) == "wan" {
							t.Errorf("step %d of %d: %s goes to WAN, although one of the groups has it all the time", step+1, from, moved)
						}
						checkExtra()
						if step++; step != from {
							return refusing && step > from
						}
						failed, refusing = true, refuse
						a.recordsCache.AddAddress(site, net.ParseIP(learned).To4(), 1000)
						return true
					}
					a, firewalls = newStrictApp(t, func() (bool, bool) {
						wasRefusing := refusing
						return fails() && !wasRefusing, false
					})
					netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
						if added != nil && fails() {
							return errors.New("injected refusal")
						}
						checkExtra()
						return nil
					})
					a.recordsCache.AddAddress(site, net.ParseIP(known).To4(), 1000)
					other := subnetGroup(2, "mt-vpn2", moved, "198.51.100.5")
					if err := a.ReplaceGroups(list(set, other)); err != nil {
						t.Fatal(err)
					}
					if g := edited(); state != "complete" { // An earlier edit has failed.
						if state == "incomplete" {
							g.content = nil
						} else {
							if err := g.ipset.Add(netip.MustParsePrefix(extra+"/32"), time.Time{}); err != nil {
								t.Fatal(err)
							}
							g.extra = true
						}
						if err := g.suspend(errors.New("the set waits"), time.Now()); len(a.RoutingStatus()) != 1 {
							t.Fatal(err)
						}
					}
					step = 0
					err := a.ReplaceGroups(list(after, subnetGroup(2, "mt-vpn2", "198.51.100.5")))
					if (err != nil) != failed {
						t.Fatalf("step %d fails: %t, the edit: %v", from, failed, err)
					}
					if !failed {
						step = 1 << 30
					}
					if route := firewalls[0].route(t, known); failed && route != "mt-vpn1" && (route != "nowhere" || !refuse) {
						t.Fatalf("step %d fails: %s goes to %s", from, known, route)
					}
					ask := func() error {
						ip := net.ParseIP(learned).To4()
						return a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1000))
					}
					// An answer that has been waiting for the end of the edit.
					if err := ask(); failed && (err == nil) != (firewalls[0].route(t, learned) == "mt-vpn1") {
						t.Fatalf("step %d fails: DNS returns %v for %s, which goes to %s", from, err, learned, firewalls[0].route(t, learned))
					}
					netfilterTools.FakeIPSetErrors(nil)
					step = 1 << 30
					if refuse && failed {
						if err := errors.Join(a.retryRoutingRestores(time.Now().Add(time.Hour)), ask()); err != nil {
							t.Fatal(err)
						}
					}
					for addr, want := range map[string]string{known: "mt-vpn1", learned: "mt-vpn1", moved: "mt-vpn2", "198.51.100.3": "wan", "198.51.100.5": "mt-vpn2", extra: "wan"} {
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

// What a set had before a failed edit is of no use once the set is restored in
// another way: here an address has left the DNS cache. More failed edits do not
// leave more of it.
func TestRealRuleSetSyncRestoredSetKeepsNothing(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const site, addr, gone = "site.example", "198.51.100.1", "198.51.100.2"
	a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
	set := nameGroup(1, "mt-vpn1", site)
	set.Rules = append(set.Rules, subnetGroup(7, "", addr).Rules...)
	a.recordsCache.AddAddress(site, net.ParseIP(gone).To4(), 1000)
	if err := a.ReplaceGroups([]*models.Group{set, subnetGroup(2, "mt-vpn2", "198.51.100.3")}); err != nil {
		t.Fatal(err)
	}
	refusing := false
	netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
		refusing = refusing || name == "rb_02000000_u4" // The first group has its new content already.
		if refusing && (added != nil || isSpare(name) || strings.HasPrefix(name, "exchange ")) {
			return errors.New("injected failure")
		}
		return nil
	})
	for i := range 3 {
		refusing = false
		if a.ReplaceGroups([]*models.Group{subnetGroup(1, "mt-vpn1", fmt.Sprintf("198.51.100.%d", 4+10*i)), subnetGroup(2, "mt-vpn2", "198.51.100.5")}) == nil || !refusing || len(a.RoutingStatus()) != 2 {
			t.Fatalf("test setup: %t, %+v", refusing, a.RoutingStatus())
		}
		sets, err := netlink.IpsetListAll()
		if len(sets) > 2*3*len(ipProtocols()) || err != nil {
			t.Fatalf("%d ipsets are left after %d failed edits, %v", len(sets), i+1, err)
		}
	}
	netfilterTools.FakeIPSetErrors(nil)
	a.recordsCache = recordsCache.New()
	if err := errors.Join(a.retryRoutingRestores(time.Now().Add(time.Hour)), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[string]string{addr: "mt-vpn1", gone: "wan", "198.51.100.3": "mt-vpn2", "198.51.100.4": "wan", "198.51.100.5": "wan"} {
		if route := firewalls[0].route(t, addr); route != want {
			t.Errorf("%s goes to %s, want %s", addr, route, want)
		}
	}
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// The kernel may still take no addresses when a set is restored that has all of
// them already.
func TestRealRuleSetSyncRestoreWithoutAdditions(t *testing.T) {
	addVPNs(t)
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	until := a.recordsCache.AddAddress("site.example", net.ParseIP("198.51.100.1").To4(), 100)
	if err := a.ReplaceGroups([]*models.Group{nameGroup(1, "mt-vpn1", "site.example")}); err != nil {
		t.Fatal(err)
	}
	a.userRuleSets[0].lose(t, addresses{netip.MustParsePrefix("198.51.100.1/32"): until})
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
		t.Fatalf("%v, %+v", err, a.RoutingStatus())
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// A set may wait although it has had everything: only the firewall has failed. If
// DNS brings another address in the meantime, the set is no longer complete. While
// the kernel refuses that address, a retry must neither take the set for restored
// nor release the VPN that a blackhole holds.
func TestRealRuleSetSyncRetryNeedsLearnedAddress(t *testing.T) {
	addVPNs(t)
	const addr, behind, own, site = "198.51.100.1", "198.51.100.2", "198.51.100.3", "blocked.example"
	ip := net.ParseIP(addr).To4()
	for _, test := range []struct {
		name          string
		iface         string
		subscriptions bool // the list of the other set
		kept          bool // the waiting set has the address, but not for as long
		meanwhile     bool // another answer brings the address for the waiting set
		waiting       int
		want          string
	}{
		{"group", netfilterTools.Blackhole, false, false, false, 2, "nowhere"},
		{"subscription", netfilterTools.Blackhole, true, false, false, 2, "nowhere"},
		{"for too short a time", netfilterTools.Blackhole, true, true, false, 2, "nowhere"},
		{"during the answer", netfilterTools.Blackhole, true, false, true, 3, "nowhere"},
		{"other VPN", "mt-vpn1", true, false, false, 1, "mt-vpn2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
			waiting := nameGroup(9, test.iface, site)
			waiting.Rules = append(waiting.Rules, subnetGroup(8, "", own).Rules...)
			other, less := subnetGroup(1, "mt-vpn2", addr, behind), subnetGroup(1, "mt-vpn2", behind)
			groups := []*models.Group{waiting}
			if test.meanwhile {
				groups = slices.Insert(groups, 0, nameGroup(2, "mt-vpn1", "late.example"))
			}
			replace := func(other *models.Group) error {
				if test.subscriptions {
					return replaceSets(a, true, other)
				}
				return a.ReplaceGroups(append([]*models.Group{other}, groups...))
			}
			if err := errors.Join(a.ReplaceGroups(groups), replace(other)); err != nil {
				t.Fatal(err)
			}
			set := a.userRuleSets[len(a.userRuleSets)-1]
			name := site
			if test.meanwhile {
				name = "late.example"
			}
			ask := func(ttl uint32) error {
				return a.routeDNSAddress([]string{name}, ip, a.recordsCache.AddAddress(name, ip, ttl))
			}
			if test.kept {
				if err := ask(100); err != nil {
					t.Fatal(err)
				}
			}
			_ = set.suspend(errors.New("the firewall fails"), time.Now())
			answered, refused := false, 0
			netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
				if answered && test.want == "nowhere" && firewalls[0].route(t, addr) != "nowhere" {
					t.Error("the retry lets the address pass")
				}
				if added == nil {
					return nil
				}
				if !strings.Contains(name, "_"+set.RuntimeKey()+"_") {
					if test.meanwhile && !answered {
						set.learn([]string{site}, netip.MustParseAddr(addr), a.recordsCache.AddAddress(site, ip, 1000))
					}
					return nil
				}
				refused++
				return errors.New("injected refusal")
			})
			if ask(1000) == nil {
				t.Fatal("DNS returned an address of a set that waits")
			}
			answered = true
			for i := range 3 {
				for addr, want := range map[string]string{addr: test.want, own: map[bool]string{true: "nowhere", false: "mt-vpn1"}[test.want == "nowhere"], behind: test.want} {
					if route := firewalls[0].route(t, addr); route != want {
						t.Fatalf("after %d retries %s goes to %s, want %s", i, addr, route, want)
					}
				}
				if status := a.RoutingStatus(); len(status) != test.waiting {
					t.Fatalf("after %d retries %d sets wait, want %d: %+v", i, len(status), test.waiting, status)
				}
				refused = 0
				if a.retryRoutingRestores(time.Now().Add(time.Duration(i+1)*time.Hour)) == nil || refused == 0 {
					t.Fatalf("retry %d has not tried to add the address", i)
				}
			}
			if replace(less) == nil {
				t.Fatal("the other set may give up an address that nobody else routes")
			}
			answered = false
			netfilterTools.FakeIPSetErrors(nil)
			if err := errors.Join(a.retryRoutingRestores(time.Now().Add(9*time.Hour)), ask(1000), replace(less)); err != nil {
				t.Fatal(err)
			}
			for addr, want := range map[string]string{addr: test.iface, own: test.iface, behind: "mt-vpn2"} {
				if want == netfilterTools.Blackhole {
					want = "nowhere"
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

// A VPN set goes on without an address that the kernel has refused. When it becomes
// a blackhole, it must have that address: another set may route it.
func TestRealRuleSetSyncRefusedAddressOfNewBlackhole(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr, own, site = "198.51.100.1", "198.51.100.2", "site.example"
	ip := net.ParseIP(addr).To4()
	for _, both := range []bool{false, true} { // whether another group changes too
		a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
		groups := func(iface, other string) []*models.Group {
			g := nameGroup(1, iface, site)
			g.Rules = append(g.Rules, subnetGroup(3, "", own).Rules...)
			return []*models.Group{g, subnetGroup(2, other, "198.51.100.9")}
		}
		check := func(moment, wantAddr, wantOwn string) {
			t.Helper()
			if got, gotOwn := firewalls[0].route(t, addr), firewalls[0].route(t, own); got != wantAddr || gotOwn != wantOwn || len(a.RoutingStatus()) != 0 {
				t.Fatalf("%s: the address goes to %s, want %s, its own one to %s, want %s; %+v", moment, got, wantAddr, gotOwn, wantOwn, a.RoutingStatus())
			}
		}
		if err := errors.Join(a.ReplaceGroups(groups("mt-vpn1", "mt-vpn1")), replaceSets(a, true, subnetGroup(5, "mt-vpn2", addr))); err != nil {
			t.Fatal(err)
		}
		netfilterTools.FakeIPSetErrors(func(_ string, added net.IP) error {
			if added != nil {
				return errors.New("injected refusal")
			}
			return nil
		})
		if a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1000)) == nil {
			t.Fatal("DNS returned an address that is not routed")
		}
		check("after the refusal", "mt-vpn2", "mt-vpn1")
		if err := a.ReplaceGroups(groups("mt-vpn2", "mt-vpn1")); err != nil {
			t.Fatalf("another VPN needs no new address: %v", err)
		}
		check("with another VPN", "mt-vpn2", "mt-vpn2")
		next := groups(netfilterTools.Blackhole, map[bool]string{false: "mt-vpn1", true: "mt-vpn2"}[both])
		if a.ReplaceGroups(next) == nil {
			t.Fatal("the new blackhole does not block one of its addresses")
		}
		check("after the failed edit", "mt-vpn2", "mt-vpn2")
		netfilterTools.FakeIPSetErrors(nil)
		if err := a.ReplaceGroups(next); err != nil {
			t.Fatal(err)
		}
		check("in the end", "nowhere", "nowhere")
		if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// Another rule may ask for an address that a set has already. It must stay as long
// as the new rule wants it, even if that is only a second longer.
func TestRealRuleSetSyncAddressStaysLongEnough(t *testing.T) {
	addVPNs(t)
	const addr = "198.51.100.1"
	ip := net.ParseIP(addr).To4()
	for _, both := range []bool{false, true} { // whether another group changes too
		for more := range uint32(4) {
			a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
			groups := func(name string, i int) []*models.Group {
				return []*models.Group{nameGroup(1, "mt-vpn1", name), subnetGroup(2, "mt-vpn2", fmt.Sprintf("198.51.100.%d", 5+i))}
			}
			if err := a.ReplaceGroups(groups("old.example", 0)); err != nil {
				t.Fatal(err)
			}
			if err := a.routeDNSAddress([]string{"old.example"}, ip, a.recordsCache.AddAddress("old.example", ip, 1000)); err != nil {
				t.Fatal(err)
			}
			until := a.recordsCache.AddAddress("new.example", ip, 1000+more)
			if err := a.ReplaceGroups(groups("new.example", map[bool]int{true: 1}[both])); err != nil {
				t.Fatal(err)
			}
			set, err := netlink.IpsetList("rb_01000000_4")
			if err != nil || len(set.Entries) != 1 {
				t.Fatalf("%v %+v", err, set)
			}
			// The kernel has cut off up to one second.
			if at := time.Now().Add(time.Duration(*set.Entries[0].Timeout+1) * time.Second); at.Before(until) {
				t.Errorf("the address is gone %s too early", until.Sub(at))
			}
			if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// An address may have been known for longer than the new rules ask for. If that edit
// fails at any exchange of ipsets, and so do the next ones, the address must keep its
// time in both families. The rollback needs no additions.
func TestRealRuleSetSyncPartialExchange(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	ips := []net.IP{net.IPv4(198, 51, 100, 1).To4(), net.ParseIP("2001:db8::1")}[:len(ipProtocols())]
	for _, both := range []bool{false, true} { // whether another group changes too
		for _, failures := range []int{1, 2, 3, 1 << 30} {
			for from, failed := 1, true; failed; from++ {
				a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
				groups := func(name string, i int) []*models.Group {
					return []*models.Group{nameGroup(1, "mt-vpn1", name), subnetGroup(2, "mt-vpn2", fmt.Sprintf("198.51.100.%d", 5+i))}
				}
				var until []time.Time
				for _, ip := range ips {
					until = append(until, a.recordsCache.AddAddress("long.example", ip, 120))
					a.recordsCache.AddAddress("short.example", ip, 10)
				}
				if err := a.ReplaceGroups(groups("long.example", 0)); err != nil {
					t.Fatal(err)
				}
				step, retrying := 0, false
				failed = false
				netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
					if strings.HasPrefix(name, "exchange ") {
						step++
						if step >= from && step-from < failures && !retrying {
							failed = true
							return errors.New("injected failure")
						}
					}
					if added != nil && failed {
						return errors.New("injected refusal")
					}
					return nil
				})
				next := groups("short.example", map[bool]int{true: 1}[both])
				if err := a.ReplaceGroups(next); (err != nil) != failed {
					t.Fatalf("exchange %d fails: %t, the edit: %v", from, failed, err)
				}
				check := func(moment string) {
					t.Helper()
					for i, ip := range ips {
						list, err := netlink.IpsetList("rb_01000000" + []string{"_4", "_6"}[i])
						if err != nil || len(list.Entries) != 1 || !list.Entries[0].IP.Equal(ip) {
							t.Fatalf("%d exchanges from %d fail, %s: %v, %+v", failures, from, moment, err, list)
						}
						// The kernel has cut off up to one second.
						if at := time.Now().Add(time.Duration(*list.Entries[0].Timeout+1) * time.Second); at.Before(until[i]) {
							t.Fatalf("%d exchanges from %d fail, %s: %s is gone %s too early", failures, from, moment, ip, until[i].Sub(at))
						}
					}
				}
				if failed {
					if waiting := len(a.RoutingStatus()); waiting == 0 {
						check("after the rollback")
					} else if failures < 2 {
						t.Fatalf("%d exchanges from %d fail: %d groups wait: %+v", failures, from, waiting, a.RoutingStatus())
					}
					retrying = true
					if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
						t.Fatalf("%d exchanges from %d have failed, and the retry needs additions: %v", failures, from, err)
					}
					check("after the retry")
				}
				netfilterTools.FakeIPSetErrors(nil)
				if err := errors.Join(checkLeftovers(a), a.ReplaceGroups(next), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// Another group blocks an address that this one lacks. It must do so as long as
// before, to the last second, but an edit that does not change that is harmless,
// however often the time has been rounded.
func TestRealRuleSetSyncHoldsToTheLastSecond(t *testing.T) {
	addVPNs(t)
	const addr = "198.51.100.1"
	ip := net.ParseIP(addr).To4()
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	lacking := nameGroup(9, netfilterTools.Blackhole, "long.example")
	groups := func(names ...string) []*models.Group {
		return []*models.Group{nameGroup(1, netfilterTools.Blackhole, names...), lacking}
	}
	a.recordsCache.AddAddress("long.example", ip, 120)
	a.recordsCache.AddAddress("short.example", ip, 119)
	time.Sleep(600 * time.Millisecond)
	if err := a.ReplaceGroups(groups("long.example")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	a.userRuleSets[1].lose(t)
	if err := a.ReplaceGroups(groups("long.example", "other.example")); err != nil {
		t.Fatalf("a harmless edit is rejected: %v", err)
	}
	if a.ReplaceGroups(groups("short.example")) == nil {
		t.Fatal("the address will be free a second too early")
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.ReplaceGroups(groups("short.example")), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// An edit or the kernel may delay an answer, also between its addresses. The client
// counts the TTL from the moment when it gets the answer, and must not use an address
// after its route has ended.
func TestRealRuleSetSyncDelayedAnswer(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	hosts := []string{"198.51.100.1", "198.51.100.2"}
	for _, test := range []struct {
		ttl      uint32
		delay    time.Duration
		answered bool
	}{{0, 0, true}, {1, 0, true}, {2, 0, true}, {2, 750 * time.Millisecond, true}, {3, 1500 * time.Millisecond, true}, {2, 1700 * time.Millisecond, false}, {1, 1500 * time.Millisecond, false}} {
		a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
		a.config.Netfilter.IPSet.AdditionalTTL = 0
		a.publishConfigLocked()
		if err := a.ReplaceGroups([]*models.Group{nameGroup(1, "mt-vpn1", "site.example")}); err != nil {
			t.Fatal(err)
		}
		netfilterTools.FakeIPSetErrors(func(_ string, added net.IP) error {
			if added.String() == hosts[1] {
				time.Sleep(test.delay)
			}
			return nil
		})
		response := ask(t, a, fmt.Sprintf("site.example. %d IN A %s", test.ttl, hosts[0]), fmt.Sprintf("site.example. %d IN A %s", test.ttl, hosts[1]))
		netfilterTools.FakeIPSetErrors(nil)
		present, err := a.userRuleSets[0].contents()
		if err != nil {
			t.Fatal(err)
		}
		if answered := response.Rcode == dns.RcodeSuccess; answered != test.answered || answered != (len(response.Answer) == len(hosts)) {
			t.Fatalf("%+v: %s", test, response)
		}
		for _, rr := range response.Answer {
			left := time.Until(present[netip.PrefixFrom(netip.MustParseAddr(rr.(*dns.A).A.String()), 32)])
			if ttl := time.Duration(rr.Header().Ttl) * time.Second; left < ttl+answerReserve/2 {
				t.Errorf("%+v: the route of %s ends after %s, the client keeps it for %s", test, rr.(*dns.A).A, left, ttl)
			}
		}
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// eventually waits for other goroutines, but not forever.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout: %s", what)
		}
	}
}

func closed(ch <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
}

// An address that a client gets while an edit begins has its former route or the
// new one. The answer is stopped halfway, so that the edit begins beside it.
func TestRealRuleSetSyncAnswerBesideEdit(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const site, addr = "site.example", "198.51.100.1"
	old, off := nameGroup(2, "mt-vpn1", site), nameGroup(2, "mt-vpn1", site)
	off.Enable = false
	moved, other := nameGroup(3, "mt-vpn2", site, "new.example"), nameGroup(2, "mt-vpn1", "old.example")
	for _, test := range []struct {
		name  string
		after []*models.Group
	}{{"replace", []*models.Group{moved}}, {"disable", []*models.Group{moved, off}}, {"move the rule", []*models.Group{moved, other}}} {
		for _, failure := range []string{"", "once", "for long"} {
			for _, subscriptions := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/subscriptions=%t", test.name, failure, subscriptions), func(t *testing.T) {
					a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
					a.publishConfigLocked() // Reading it must not need the lock.
					// This set is asked first, and the test holds its lock.
					busy, before := nameGroup(1, "mt-vpn1", "busy.example"), []*models.Group{old}
					after := test.after
					if !subscriptions {
						before, after = append([]*models.Group{busy}, before...), append([]*models.Group{busy}, after...)
					} else if err := a.ReplaceGroups([]*models.Group{busy}); err != nil {
						t.Fatal(err)
					}
					if err := replaceSets(a, subscriptions, before...); err != nil {
						t.Fatal(err)
					}
					a.userRuleSets[0].locker.Lock()
					releaseAnswer := sync.OnceFunc(a.userRuleSets[0].locker.Unlock)
					defer releaseAnswer()
					editing, resume := make(chan struct{}), make(chan struct{})
					releaseEdit := sync.OnceFunc(func() { close(resume) })
					defer releaseEdit()
					var refused atomic.Bool
					netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
						if refused.Load() && failure == "for long" {
							return errors.New("injected refusal")
						}
						if strings.Contains(set, "03000000_") && added != nil && !refused.Swap(true) {
							close(editing)
							<-resume
							if failure != "" {
								return errors.New("injected refusal")
							}
						}
						return nil
					})
					// new.example gives the new set something to add in any case.
					a.recordsCache.AddAddress("new.example", net.ParseIP("203.0.113.9").To4(), 1000)
					start := func(run func()) func() bool {
						done := make(chan struct{})
						go func() {
							defer close(done)
							run()
						}()
						return closed(done)
					}
					var response, unrelated *dns.Msg
					var err error
					answered := start(func() { response = ask(t, a, site+". 100 IN A "+addr) })
					eventually(t, "the answer locks out edits", func() bool {
						if a.stateMu.TryLock() {
							a.stateMu.Unlock()
							return false
						}
						return true
					})
					edited := start(func() { err = replaceSets(a, subscriptions, after...) })
					eventually(t, "the edit waits for the answer", func() bool {
						if a.stateMu.TryRLock() {
							a.stateMu.RUnlock()
							return false
						}
						return true
					})
					eventually(t, "an answer without a rule does not wait", start(func() {
						unrelated = ask(t, a, "unrelated.example. 100 IN A 203.0.113.50")
					}))
					if closed(editing)() || unrelated.Rcode != dns.RcodeSuccess {
						t.Errorf("the edit runs beside an answer: %t, an answer without a rule: %s", closed(editing)(), unrelated)
					}
					releaseAnswer()
					eventually(t, "the client gets the answer", answered)
					eventually(t, "the edit begins", closed(editing))
					if route := firewalls[0].route(t, addr); response.Rcode != dns.RcodeSuccess || route == "wan" {
						t.Errorf("the address goes to %s in the middle of the edit, DNS has returned %s", route, response)
					}
					releaseEdit()
					eventually(t, "the edit ends", edited)
					want := map[bool]string{true: "mt-vpn2", false: "mt-vpn1"}[failure == ""]
					if failure == "for long" && len(a.RoutingStatus()) != 0 {
						want = "nowhere"
					}
					if route := firewalls[0].route(t, addr); (err != nil) != (failure != "") || route != want {
						t.Errorf("the address goes to %s after the edit, want %s: %v", route, want, err)
					}
					netfilterTools.FakeIPSetErrors(nil)
					if err := errors.Join(replaceSets(a, true), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
						t.Fatal(err)
					}
				})
			}
		}
	}
}

// ask gives an answer to the hook and returns what the client gets.
func ask(t *testing.T, a *App, records ...string) *dns.Msg {
	t.Helper()
	query, reply := new(dns.Msg), new(dns.Msg)
	query.SetQuestion("site.example.", dns.TypeA)
	reply.SetReply(query)
	for _, text := range records {
		rr, err := dns.NewRR(text)
		if err != nil {
			t.Error(err)
			return reply
		}
		reply.Answer = append(reply.Answer, rr)
	}
	response, err := a.dnsResponseHook(nil, *query, *reply, "udp")
	if err != nil {
		t.Error(err)
	}
	if response == nil {
		return reply
	}
	return response
}

// While an edit delays an answer, a newer one may bring another CNAME. The older one
// must not replace it when it gets its routes at last.
func TestRealRuleSetSyncDelayedAnswerKeepsNewerCNAME(t *testing.T) {
	addVPNs(t)
	for _, additional := range []time.Duration{0, time.Hour} {
		a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
		a.config.Netfilter.IPSet.AdditionalTTL = additional
		a.publishConfigLocked()
		if err := a.ReplaceGroups([]*models.Group{nameGroup(1, "mt-vpn1", "site.example")}); err != nil {
			t.Fatal(err)
		}
		g := a.userRuleSets[0]
		var clients sync.WaitGroup
		g.locker.Lock()
		for i, target := range []string{"first", "second"} {
			clients.Go(func() {
				host := fmt.Sprintf("198.51.100.%d", 1+i)
				if response := ask(t, a, "site.example. 60 IN CNAME "+target+".example.", target+".example. 60 IN A "+host); len(response.Answer) != 2 {
					t.Errorf("no route for %s: %s", host, response)
				}
			})
			eventually(t, "the answer is recorded", func() bool { return len(a.recordsCache.GetAddresses(target+".example")) != 0 })
			time.Sleep(time.Duration(800-300*i) * time.Millisecond)
		}
		g.locker.Unlock()
		clients.Wait()
		ask(t, a, "first.example. 60 IN A 198.51.100.3")
		ask(t, a, "second.example. 60 IN A 198.51.100.4")
		present, err := g.contents()
		if err != nil {
			t.Fatal(err)
		}
		for host, want := range map[string]bool{"198.51.100.1/32": true, "198.51.100.2/32": true, "198.51.100.3/32": false, "198.51.100.4/32": true} {
			if _, found := present[netip.MustParsePrefix(host)]; found != want {
				t.Errorf("additional TTL %s: %s has a route: %t, want %t", additional, host, found, want)
			}
		}
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// What the ipsets had before an edit is only needed until its end. It may be large,
// so nothing may refer to it any more, whether the edit has failed or not.
func TestRealRuleSetSyncFreesFormerContent(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	for failed, from := true, 1; failed; from++ {
		a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
		groups := func(i int) []*models.Group {
			return []*models.Group{subnetGroup(1, "mt-vpn1", fmt.Sprintf("198.51.100.%d", 1+i)), subnetGroup(2, "mt-vpn2", fmt.Sprintf("198.51.100.%d", 2-i))}
		}
		if err := a.ReplaceGroups(groups(0)); err != nil {
			t.Fatal(err)
		}
		former := map[weak.Pointer[netfilterTools.FormerIPSet]]bool{}
		step := 0
		failed = false
		netfilterTools.FakeIPSetErrors(func(string, net.IP) error {
			for _, g := range a.userRuleSets {
				for _, content := range g.former {
					former[weak.Make(content.FormerIPSet)] = true
				}
			}
			if step++; step == from {
				failed = true
				return errors.New("injected failure")
			}
			return nil
		})
		if err := a.ReplaceGroups(groups(1)); err != nil && !failed || len(a.RoutingStatus()) != 0 {
			t.Fatalf("step %d fails: %t, %v, %+v", from, failed, err, a.RoutingStatus())
		}
		netfilterTools.FakeIPSetErrors(nil)
		runtime.GC()
		for content := range former {
			if content.Value() != nil {
				t.Errorf("step %d fails: %t, a former content is still in memory", from, failed)
			}
		}
		if !failed && len(former) == 0 {
			t.Fatal("test setup: the edit has not kept anything")
		}
		if err := errors.Join(checkLeftovers(a), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// DNS rejects an address as long as another set lacks it, so a VPN set with the name
// does not get it either. When that set becomes a blackhole, it must have the
// address: by then the other one routes it again.
func TestRealRuleSetSyncRejectedAddressOfNewBlackhole(t *testing.T) {
	addVPNs(t)
	const addr, site = "198.51.100.1", "site.example"
	ip := net.ParseIP(addr).To4()
	a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
	groups := func(iface string) []*models.Group {
		return []*models.Group{subnetGroup(9, "mt-vpn1", addr), nameGroup(1, iface, site)}
	}
	if err := a.ReplaceGroups(groups("mt-vpn2")); err != nil {
		t.Fatal(err)
	}
	a.userRuleSets[0].lose(t)
	if a.routeDNSAddress([]string{site}, ip, a.recordsCache.AddAddress(site, ip, 1000)) == nil {
		t.Fatal("DNS returned an address that is not routed")
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 || firewalls[0].route(t, addr) != "mt-vpn1" {
		t.Fatalf("test setup: %v, %+v, %s", err, a.RoutingStatus(), firewalls[0].route(t, addr))
	}
	if err := a.ReplaceGroups(groups(netfilterTools.Blackhole)); err != nil {
		t.Fatal(err)
	}
	if route := firewalls[0].route(t, addr); route != "nowhere" {
		t.Fatalf("the blackhole does not block an address of its name, which goes to %s", route)
	}
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}
