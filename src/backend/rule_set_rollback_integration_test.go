//go:build integration && linux

package magitrickle

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// strictFirewall rejects what the kernel would: jumps to missing chains and
// matches on missing sets. A failed commit changes nothing, or only the mangle
// table if it is partial: iptables-restore commits them one by one.
type strictFirewall struct {
	*iptables.FakeIPTables
	fail func() (fail, partial bool)
}

func (f *strictFirewall) Restore(data []byte) error {
	if fail, partial := f.fail(); fail {
		for _, table := range bytes.SplitAfter(data, []byte("COMMIT\n")) {
			if partial && bytes.Contains(table, []byte("*mangle\n")) {
				if err := f.restore(table); err != nil {
					return err
				}
			}
		}
		return errors.New("injected failure")
	}
	return f.restore(data)
}

func (f *strictFirewall) restore(data []byte) error {
	saved, err := f.Save()
	if err != nil {
		return err
	}
	next := iptables.NewFakeIPTables(f.Proto())
	if err := errors.Join(next.Restore(saved), next.Restore(data)); err != nil {
		return err
	}
	if err := checkReferences(next); err != nil {
		return err
	}
	f.FakeIPTables = next
	return nil
}

func checkReferences(f *iptables.FakeIPTables) error {
	saved, err := f.Save()
	if err != nil {
		return err
	}
	table := ""
	for _, line := range strings.Split(string(saved), "\n") {
		if strings.HasPrefix(line, "*") {
			table = line[1:]
		}
		fields := strings.Fields(line)
		for i := range fields[:max(0, len(fields)-1)] {
			switch value := fields[i+1]; fields[i] {
			case "-j":
				if strings.HasPrefix(value, "RB_") && !f.ChainExists(table, value) {
					return fmt.Errorf("%s: no chain for %q", table, line)
				}
			case "--match-set":
				if _, err := netlink.IpsetList(value); err != nil {
					return fmt.Errorf("%s: no set for %q: %w", table, line, err)
				}
			}
		}
	}
	return nil
}

var markPattern = regexp.MustCompile(`(--set-xmark|--mark) \S+`)

// rules returns the comparable content of a table. Marks depend on the history
// of a set, and the order of jumps in FORWARD and POSTROUTING has no effect.
func (f *strictFirewall) state(t *testing.T) []string {
	t.Helper()
	saved, err := f.Save()
	if err != nil {
		t.Fatal(err)
	}
	var ordered, unordered []string
	table := ""
	for _, line := range strings.Split(string(saved), "\n") {
		if strings.HasPrefix(line, "*") {
			table = line[1:]
		}
		line = table + " " + markPattern.ReplaceAllString(line, "$1 MARK")
		if strings.Contains(line, "-A FORWARD") || strings.Contains(line, "-A POSTROUTING") {
			unordered = append(unordered, line)
		} else {
			ordered = append(ordered, line)
		}
	}
	slices.Sort(unordered)
	return append(ordered, unordered...)
}

func ipProtocols() []iptables.Protocol {
	if _, err := os.Stat("/proc/net/if_inet6"); err == nil {
		return []iptables.Protocol{iptables.ProtocolIPv4, iptables.ProtocolIPv6}
	}
	return []iptables.Protocol{iptables.ProtocolIPv4}
}

// newStrictApp returns a running App whose commits fail while fail says so.
func newStrictApp(t *testing.T, fail func() (fail, partial bool)) (*App, []*strictFirewall) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var firewalls []*strictFirewall
	nh := &netfilterTools.Helper{ChainPrefix: "RB_", IpsetPrefix: "rb_", StartIdx: 30000}
	nh.FakeEgressGuard("raw_out")
	for _, proto := range ipProtocols() {
		f := &strictFirewall{FakeIPTables: iptables.NewFakeIPTables(proto), fail: fail}
		f.SetInitialRules("raw_out", "POSTROUTING", nil)
		ipt := iptables.NewIPTables(f)
		for table, chain := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD", "nat": "POSTROUTING"} {
			check(ipt.RegisterChainPatch(table, chain))
		}
		if proto == iptables.ProtocolIPv4 {
			nh.IPTables4 = ipt
		} else {
			nh.IPTables6 = ipt
		}
		firewalls = append(firewalls, f)
	}
	check(nh.InitRouting())
	check(nh.InitEgressGuard())
	a := &App{config: constant.DefaultAppConfig, nfHelper: nh, recordsCache: recordsCache.New()}
	a.enabled.Store(true)
	t.Cleanup(func() {
		if t.Failed() { // Do not confuse the next test.
			_ = nh.CleanIPSets()
			_ = nh.CleanIPRules()
		}
	})
	return a, firewalls
}

// addVPNs creates the interfaces, so that groups get real routes to them.
func addVPNs(t *testing.T) {
	t.Helper()
	for _, name := range []string{"mt-vpn1", "mt-vpn2"} {
		vpn := &netlink.Bridge{LinkAttrs: netlink.LinkAttrs{Name: name}}
		if err := errors.Join(netlink.LinkAdd(vpn), netlink.LinkSetUp(vpn)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = netlink.LinkDel(vpn) })
	}
}

func siteGroup(id byte, iface string, enable bool) *models.Group {
	return &models.Group{ID: intID.ID{id}, Interface: iface, Enable: enable, Rules: []*models.Rule{
		{ID: intID.ID{id, 1}, Type: models.RuleTypeDomain, Rule: fmt.Sprintf("site%d.example", id), Enable: true},
		{ID: intID.ID{id, 2}, Type: models.RuleTypeSubnet, Rule: fmt.Sprintf("198.51.100.%d/32", id), Enable: true},
		{ID: intID.ID{id, 3}, Type: models.RuleTypeDomain, Rule: "shared.example", Enable: true},
		{ID: intID.ID{id, 4}, Type: models.RuleTypeSubnet, Rule: "192.0.2.0/24", Enable: true},
	}}
}

func ipsetOf(g *models.Group) string {
	if isDirect(g.Interface) {
		return "rb_" + g.ID.String() + "_d_4"
	}
	return "rb_" + g.ID.String() + "_4"
}

// checkLeftovers compares what is in the kernel with what the groups need.
func checkLeftovers(a *App) error {
	want := map[string]int{}
	for _, g := range a.userRuleSets {
		if g.ConfiguredEnabled() {
			want["ipsets"] += len(ipProtocols())
			if !isDirect(g.RouteInterface()) {
				want["rules"] += len(ipProtocols())
				want["blackhole routes"] += len(ipProtocols())
			}
		}
	}
	got := map[string]int{}
	sets, err := netlink.IpsetListAll()
	if err != nil {
		return err
	}
	for _, set := range sets {
		if strings.HasPrefix(set.SetName, a.nfHelper.IpsetPrefix) {
			got["ipsets"]++
		}
	}
	for _, proto := range ipProtocols() {
		rules, err := netlink.RuleList(familyOf(proto))
		if err != nil {
			return err
		}
		for _, rule := range rules {
			if rule.Mark >= a.nfHelper.StartIdx {
				got["rules"]++
			}
		}
		routes, err := netlink.RouteListFiltered(familyOf(proto), &netlink.Route{}, netlink.RT_FILTER_TABLE)
		if err != nil {
			return err
		}
		for _, route := range routes {
			if route.Type == unix.RTN_BLACKHOLE && route.Table >= int(a.nfHelper.StartIdx) {
				got["blackhole routes"]++
			}
		}
	}
	if !maps.Equal(got, want) {
		return fmt.Errorf("the kernel has %v, the groups need %v", got, want)
	}
	return nil
}

// A commit may fail at any moment of an edit and for any time. Whatever the
// edit did by then, the firewall must stay complete for every group: a later
// commit succeeds, a set that could not be restored is reported and retried,
// and no DNS answer is passed without a route meanwhile.
func TestRealRuleSetSyncRollback(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	group := siteGroup
	with := func(g *models.Group, change func(*models.Group)) *models.Group {
		changed := *g
		change(&changed)
		return &changed
	}
	disable := func(g *models.Group) *models.Group { return with(g, func(g *models.Group) { g.Enable = false }) }
	via := func(g *models.Group, iface string) *models.Group {
		return with(g, func(g *models.Group) { g.Interface = iface })
	}
	fewer := func(g *models.Group) *models.Group { return with(g, func(g *models.Group) { g.Rules = g.Rules[:1] }) }
	rulesFrom := func(g, other *models.Group) *models.Group {
		return with(g, func(g *models.Group) { g.Rules = other.Rules })
	}
	vpn1, vpn2, direct, off := group(1, "mt-vpn1", true), group(2, "mt-vpn2", true), group(3, netfilterTools.Direct, true), group(4, "mt-vpn1", false)
	added := group(5, "mt-vpn2", true)
	before := []*models.Group{vpn1, vpn2, direct, off}
	addVPNs(t)

	for _, edit := range []struct {
		name  string
		after []*models.Group
		apply func(*App) error // replaces the whole list if nil
	}{
		{"delete one", []*models.Group{vpn2, direct, off}, func(a *App) error {
			_, err := a.RemoveGroupByID(vpn1.ID)
			return err
		}},
		{"add one", append(slices.Clone(before), added), func(a *App) error { return a.AddGroup(added) }},
		{"remove", []*models.Group{vpn2, direct, off}, nil},
		{"remove direct", []*models.Group{vpn1, vpn2, off}, nil},
		{"remove and reorder", []*models.Group{direct, vpn2, off}, nil},
		{"reorder", []*models.Group{vpn2, vpn1, off, direct}, nil},
		{"disable", []*models.Group{disable(vpn1), vpn2, direct, off}, nil},
		{"disable direct", []*models.Group{vpn1, vpn2, disable(direct), off}, nil},
		{"enable", []*models.Group{vpn1, vpn2, direct, with(off, func(g *models.Group) { g.Enable = true })}, nil},
		{"to direct", []*models.Group{via(vpn1, netfilterTools.Direct), vpn2, direct, off}, nil},
		{"to direct and rules", []*models.Group{via(fewer(vpn1), netfilterTools.Direct), vpn2, direct, off}, nil},
		{"from direct and rules", []*models.Group{vpn1, vpn2, via(fewer(direct), "mt-vpn1"), off}, nil},
		{"from direct", []*models.Group{vpn1, vpn2, via(direct, "mt-vpn1"), off}, nil},
		{"interface and rules", []*models.Group{via(fewer(vpn1), "mt-vpn2"), fewer(vpn2), direct, off}, nil},
		{"add, disable and remove", []*models.Group{added, disable(vpn2), direct, off}, nil},
		{"everything", []*models.Group{via(direct, "mt-vpn2"), added, via(fewer(vpn2), netfilterTools.Direct)}, nil},
		{"move to a new one and remove", []*models.Group{fewer(vpn1), rulesFrom(added, vpn1), direct, off}, nil},
		{"move and swap modes", []*models.Group{
			rulesFrom(via(vpn1, netfilterTools.Direct), direct), vpn2, rulesFrom(via(direct, "mt-vpn1"), vpn1), off,
		}, nil},
		{"rules and reorder", []*models.Group{vpn2, rulesFrom(vpn1, vpn2), direct, off}, nil},
		{"move, remove and reorder", []*models.Group{rulesFrom(added, vpn1), direct, rulesFrom(vpn1, vpn2), off}, nil},
	} {
		t.Run(edit.name, func(t *testing.T) {
			calls, from, count, partial := 0, 0, 0, false
			ask := func() {} // clients also ask while an edit is running
			checkRoutes := func() {}
			a, firewalls := newStrictApp(t, func() (bool, bool) {
				ask()
				checkRoutes()
				calls++
				return calls >= from && calls < from+count, partial && calls == from
			})
			// At any moment traffic takes its old way, its new way or none. Only
			// after a failure an address may lose its exemption from VPN.
			stillRouted := func() {
				t.Helper()
				for _, addr := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4", "198.51.100.5", "192.0.2.1"} {
					was, will := wantedRoute(before, addr), wantedRoute(edit.after, addr)
					exempted := func(groups []*models.Group) bool {
						vpn := slices.DeleteFunc(slices.Clone(groups), func(g *models.Group) bool { return isDirect(g.Interface) })
						return wantedRoute(groups, addr) == "wan" && wantedRoute(vpn, addr) != "wan"
					}
					got := firewalls[0].route(t, addr)
					if from != 0 && got != "wan" && (exempted(before) || exempted(edit.after)) {
						continue
					}
					if got != was && got != will && got != "nowhere" {
						t.Fatalf("commits %d+%d fail (partial=%t): during commit %d packets to %s go through %s, not through %s or %s", from, count, partial, calls+1, addr, got, was, will)
					}
				}
			}
			state := func() (all [][]string) {
				t.Helper()
				for _, f := range firewalls {
					all = append(all, f.state(t))
				}
				return all
			}
			// reset starts every case with the same groups and an empty cache.
			reset := func() {
				t.Helper()
				from, count = 0, 0
				check(a.ReplaceGroups(nil))
				a.recordsCache = recordsCache.New()
				check(a.ReplaceGroups(before))
			}
			reset()
			stateBefore := state()
			apply := edit.apply
			if apply == nil {
				apply = func(a *App) error { return a.ReplaceGroups(edit.after) }
			}
			calls = 0
			checkRoutes = stillRouted
			check(apply(a))
			checkRoutes = func() {}
			cleanCalls, stateAfter := calls, state()
			if reflect.DeepEqual(stateBefore, stateAfter) {
				t.Fatal("test setup: the edit does not change the firewall")
			}
			for start := 1; start <= cleanCalls; start++ {
				for i := range 18 {
					// Then the firewall is repaired, the edit is repeated, or all
					// groups are renamed.
					length, next := []int{1, 4, 1000}[i/6], []string{"repair", "repeat", "rename"}[i%3]
					reset()
					calls, from, count, partial = 0, start, length, i/3%2 == 1
					ask = func() {
						t.Helper()
						if a.stateMu.TryRLock() {
							t.Fatalf("commits %d+%d failed (partial=%t): commit %d does not exclude DNS answers", start, length, partial, calls+1)
						}
						for _, g := range slices.Concat(before, edit.after) {
							if g.Enable && !a.concernsRouting([]dnsRoute{{names: []string{g.Rules[0].Rule}}}) {
								t.Fatalf("commits %d+%d failed (partial=%t): during commit %d a DNS answer for group %s does not wait", start, length, partial, calls+1, g.ID)
							}
						}
					}
					checkRoutes = stillRouted
					err := apply(a)
					stillRouted()
					ask, checkRoutes, count = func() {}, func() {}, 0
					fatal := func(format string, args ...any) {
						t.Helper()
						t.Fatalf("commits %d+%d failed (partial=%t): %s\nedit error: %v", start, length, partial, fmt.Sprintf(format, args...), err)
					}
					want, wantState := before, stateBefore
					if err == nil {
						want, wantState = edit.after, stateAfter
					}
					if got, _ := a.GroupSnapshot(); !reflect.DeepEqual(got, want) {
						fatal("unexpected groups after the edit")
					}
					// Clients ask at any moment, also before anything is repaired. An
					// answer may pass only if the kernel has all rules of its group.
					checkDNS := func(when string) {
						t.Helper()
						pending := make(map[intID.ID]bool)
						for _, status := range a.RoutingStatus() {
							pending[status.ID] = true
						}
						got := state()
						for i, g := range a.userRuleSets {
							if !g.ConfiguredEnabled() {
								continue
							}
							matched, err := g.addDNSAddress([]string{g.Model().Rules[0].Rule}, netip.AddrFrom4([4]byte{203, 0, 113, byte(i + 1)}), time.Now().Add(time.Minute), false)
							if !matched || (err != nil) != pending[g.IDValue()] {
								fatal("%s: a DNS answer for group %s: matched=%t pending=%t err=%v", when, g.IDValue(), matched, pending[g.IDValue()], err)
							}
							if err != nil {
								if slices.Contains(before, g.Model()) && slices.Contains(edit.after, g.Model()) {
									fatal("%s: group %s is suspended, but the edit does not change it", when, g.IDValue())
								}
								continue
							}
							for family := range got {
								if got, want := rulesOf(got[family], g), rulesOf(wantState[family], g); !slices.Equal(got, want) {
									fatal("%s: a DNS answer for group %s passed without its rules:\n%s\nwant:\n%s", when, g.IDValue(), strings.Join(got, "\n"), strings.Join(want, "\n"))
								}
							}
						}
					}
					// All groups have this site and this subnet, so their order decides
					// on the route. The subnet also applies to sites without a rule.
					checkOrder := func(when string) error {
						t.Helper()
						err := a.routeDNSAddress([]string{"shared.example"}, net.IPv4(203, 0, 113, 100).To4(), time.Now().Add(time.Minute))
						if subnetErr := a.routeDNSAddress([]string{"other.example"}, net.IPv4(192, 0, 2, 1).To4(), time.Now().Add(time.Minute)); (err == nil) != (subnetErr == nil) {
							fatal("%s: answers for a shared site and a shared subnet differ: %v, %v", when, err, subnetErr)
						}
						for family, rules := range state() {
							// What is left of a group that was not added does not
							// matter as long as it is empty.
							empty := func(line string) bool {
								return slices.ContainsFunc(a.droppedRuleSets, func(g *RuleSet) bool {
									found, err := g.contains(netip.AddrFrom4([4]byte{203, 0, 113, 100}))
									return strings.Contains(line, g.RuntimeKey()) && !found && err == nil
								})
							}
							order := func(rules []string) []string {
								return slices.DeleteFunc(slices.Clone(rules), func(line string) bool {
									return !strings.Contains(line, "-A RB_GROUPS ") || empty(line)
								})
							}
							if err == nil && !slices.Equal(order(rules), order(wantState[family])) {
								fatal("%s: a DNS answer passed in spite of the wrong order:\n%s", when, strings.Join(order(rules), "\n"))
							}
						}
						return err
					}
					checkDNS("after the edit")
					_ = checkOrder("after the edit")
					if err := a.commitIPTables(); err != nil {
						fatal("the next commit fails: %v", err)
					}
					checkDNS("after the next commit")
					if err := checkOrder("after the next commit"); err != nil && len(a.RoutingStatus()) == 0 {
						fatal("the order is right, but DNS does not answer: %v", err)
					}
					// Clients still have older addresses, so a suspended group must
					// keep the rules that hold its traffic.
					for _, g := range a.userRuleSets {
						if !g.ConfiguredEnabled() || isDirect(g.RouteInterface()) {
							continue
						}
						for _, f := range firewalls {
							if !f.routes(g) || !strings.Contains(strings.Join(f.state(t), "\n"), "raw_out -A RB_GUARD -m set --match-set rb_"+g.RuntimeKey()) {
								fatal("group %s is not protected:\n%s", g.IDValue(), strings.Join(f.state(t), "\n"))
							}
							if mark := f.GetRules("mangle", "RB_"+g.RuntimeKey())[0][3]; !markIsRouted(t, f.Proto(), mark) {
								fatal("mark %s of group %s has no table", mark, g.IDValue())
							}
						}
						if !hasSubnet(g) {
							fatal("the ipset of group %s lacks its subnet", g.IDValue())
						}
					}
					if next == "repair" {
						var err error
						if start%2 == 0 {
							err = a.retryRoutingRestores(time.Now().Add(time.Hour))
						} else {
							err = a.reapplyFirewall() // from the event loop
						}
						if err != nil || len(a.RoutingStatus()) != 0 {
							fatal("recovery failed: %v, status %+v", err, a.RoutingStatus())
						}
						for _, g := range a.userRuleSets {
							if g.ConfiguredEnabled() && !hasSubnet(g) {
								fatal("the ipset of group %s lacks its subnet", g.IDValue())
							}
						}
						checkDNS("after the recovery")
						if err := checkLeftovers(a); err != nil {
							fatal("after the recovery: %v", err)
						}
						// The firmware rebuilds its tables and calls the hook.
						for _, f := range firewalls {
							f.FakeIPTables = iptables.NewFakeIPTables(f.Proto())
						}
						if err := a.commitIPTables(); err != nil {
							fatal("the commit after a rebuild fails: %v", err)
						}
						if got := state(); !reflect.DeepEqual(got, wantState) {
							fatal("unexpected firewall:\n%s\nwant:\n%s", strings.Join(got[0], "\n"), strings.Join(wantState[0], "\n"))
						}
						for _, f := range firewalls {
							for _, g := range a.userRuleSets {
								for _, rule := range f.GetRules("mangle", "RB_"+g.RuntimeKey()) {
									if i := slices.Index(rule, "--set-xmark"); i >= 0 && !markIsRouted(t, f.Proto(), rule[i+1]) {
										fatal("mark %s of group %s has no table", rule[i+1], g.IDValue())
									}
								}
							}
						}
					}
					if next == "rename" {
						current, _ := a.GroupSnapshot()
						for i, g := range current {
							current[i] = with(g, func(g *models.Group) { g.Name = "renamed" })
						}
						if err := a.ReplaceGroups(current); err != nil {
							fatal("renaming fails: %v", err)
						}
						if got := state(); len(a.RoutingStatus()) != 0 || !reflect.DeepEqual(got, wantState) {
							fatal("after renaming: status %+v, unexpected firewall:\n%s\nwant:\n%s", a.RoutingStatus(), strings.Join(got[0], "\n"), strings.Join(wantState[0], "\n"))
						}
						// Only the rest of a group that was not added may wait.
						if err := errors.Join(a.retryRoutingRestores(time.Now().Add(time.Hour)), checkLeftovers(a)); err != nil {
							fatal("after renaming: %v", err)
						}
					}
					if err := a.ReplaceGroups(edit.after); err != nil {
						fatal("the repeated edit fails: %v", err)
					}
					if status := a.RoutingStatus(); len(status) != 0 {
						fatal("the repeated edit left a status: %+v", status)
					}
					if err := checkLeftovers(a); err != nil {
						fatal("after the repeated edit: %v", err)
					}
					if got := state(); !reflect.DeepEqual(got, stateAfter) {
						fatal("unexpected firewall after the repeated edit:\n%s\nwant:\n%s", strings.Join(got[0], "\n"), strings.Join(stateAfter[0], "\n"))
					}
				}
			}
			check(a.ReplaceGroups(nil))
			check(checkLeftovers(a))
		})
	}
}

// hasSubnet reports whether the ipset holds the subnet rule of a siteGroup.
func hasSubnet(g *RuleSet) bool {
	for _, rule := range g.Model().Rules {
		if rule.Type == models.RuleTypeSubnet {
			found, err := g.contains(netip.MustParsePrefix(rule.Rule).Addr())
			return found && err == nil
		}
	}
	return true
}

// uses reports whether the chain reads an ipset of the group.
func (f *strictFirewall) uses(chain string, g *RuleSet) bool {
	return slices.ContainsFunc(f.GetRules("mangle", chain), func(rule []string) bool {
		return slices.ContainsFunc(rule, func(s string) bool { return strings.HasPrefix(s, "rb_"+g.RuntimeKey()+"_") })
	})
}

// links reports whether the traffic of the group gets its own route.
func (f *strictFirewall) links(g *RuleSet) bool {
	if isDirect(g.RouteInterface()) {
		return f.uses("RB_ROUTE", g)
	}
	return f.uses("RB_GROUPS", g) && len(f.GetRules("mangle", "RB_"+g.RuntimeKey())) == 2
}

// routes also reports whether that is its only route.
func (f *strictFirewall) routes(g *RuleSet) bool {
	return f.links(g) && (isDirect(g.RouteInterface()) || !f.uses("RB_ROUTE", g))
}

// rulesOf returns the rules in which the name of the group's set or chain occurs.
func rulesOf(state []string, g *RuleSet) (rules []string) {
	for _, line := range state {
		if strings.Contains(line, "_"+g.RuntimeKey()) {
			rules = append(rules, line)
		}
	}
	return rules
}

// route returns the interface that packets to an address take, "wan" if they are
// left alone and "nowhere" if they are held.
func (f *strictFirewall) route(t *testing.T, addr string) string {
	t.Helper()
	contains := func(rule []string) bool {
		i := slices.Index(rule, "--match-set")
		if i < 0 {
			return false
		}
		found, err := netlink.IpsetTest(rule[i+1], &netlink.IPSetEntry{IP: netip.MustParseAddr(addr).AsSlice(), CIDR: 32})
		return found && err == nil
	}
	if slices.ContainsFunc(f.GetRules("mangle", "RB_ROUTE"), contains) {
		return "wan"
	}
	mark := 0
	for _, chain := range []string{"RB_SUBS", "RB_GROUPS"} {
		for _, rule := range f.GetRules("mangle", chain) {
			if contains(rule) {
				mark, _ = markOf(f.GetRules("mangle", rule[len(rule)-1])[0][3])
			}
		}
	}
	rules, err := netlink.RuleList(unix.AF_INET)
	if err != nil {
		t.Fatal(err)
	}
	if mark == 0 || !slices.ContainsFunc(rules, func(r netlink.Rule) bool { return r.Mark == uint32(mark) }) {
		return "wan"
	}
	routes, err := netlink.RouteListFiltered(unix.AF_INET, &netlink.Route{Table: mark}, netlink.RT_FILTER_TABLE)
	if err != nil {
		t.Fatal(err)
	}
	for _, route := range routes {
		if route.LinkIndex != 0 && route.Type == unix.RTN_UNICAST {
			link, err := netlink.LinkByIndex(route.LinkIndex)
			if err != nil {
				t.Fatal(err)
			}
			return link.Attrs().Name
		}
	}
	return "nowhere"
}

// wantedRoute returns the route that groups give to an address.
func wantedRoute(groups []*models.Group, addr string) string {
	route := "wan"
	for _, g := range groups {
		for _, rule := range g.Rules {
			if !g.Enable || rule.Type != models.RuleTypeSubnet || !netip.MustParsePrefix(rule.Rule).Contains(netip.MustParseAddr(addr)) {
				continue
			}
			if isDirect(g.Interface) {
				return "wan"
			}
			route = g.Interface
		}
	}
	return route
}

func familyOf(proto iptables.Protocol) int {
	if proto == iptables.ProtocolIPv6 {
		return unix.AF_INET6
	}
	return unix.AF_INET
}

// markOf reads the value of MARK --set-xmark.
func markOf(value string) (int, error) {
	mark, err := strconv.ParseUint(strings.TrimSuffix(value, "/0xffffffff"), 0, 32)
	return int(mark), err
}

func markIsRouted(t *testing.T, proto iptables.Protocol, value string) bool {
	t.Helper()
	family := familyOf(proto)
	mark, err := markOf(value)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := netlink.RuleList(family)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(rules, func(r netlink.Rule) bool { return r.Mark == uint32(mark) && r.Table == mark }) {
		return false
	}
	routes, err := netlink.RouteListFiltered(family, &netlink.Route{Table: mark}, netlink.RT_FILTER_TABLE)
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(routes, func(r netlink.Route) bool { return r.Type == unix.RTN_BLACKHOLE })
}

// A group that waits for recovery must answer no DNS and must not get in the
// way of edits that have nothing to do with it.
func TestRealRuleSetSyncEditsBesidePendingGroup(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	broken, healthy, direct := siteGroup(1, "mt-vpn1", true), siteGroup(2, "mt-vpn2", true), siteGroup(3, netfilterTools.Direct, true)
	check(a.ReplaceGroups([]*models.Group{broken, healthy, direct}))
	set := a.userRuleSets[0]
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	netfilterTools.FakeIPSetErrors(func(name string, added net.IP) error {
		if added != nil && strings.Contains(name, "_"+set.RuntimeKey()+"_") {
			return errors.New("injected failure")
		}
		return nil
	})
	fewer := *broken
	fewer.Rules = fewer.Rules[:2]
	fail := func() {
		t.Helper()
		if err := a.ReplaceGroups([]*models.Group{&fewer, healthy, direct}); err == nil {
			t.Fatal("test setup: the edit did not fail")
		}
	}
	// Its set stays as it was, so the group goes on working.
	fail()
	if status := a.RoutingStatus(); len(status) != 0 {
		t.Fatalf("a rejected edit suspended an intact group: %+v", status)
	}
	set.forget()
	runIPSet(t, "del", ipsetOf(broken), "198.51.100.1")
	fail()
	first := a.RoutingStatus()
	if len(first) != 1 || first[0].ID != broken.ID || first[0].RetryDelaySeconds != 60 {
		t.Fatalf("unexpected status after the failure: %+v", first)
	}
	checkPending := func() {
		t.Helper()
		status := a.RoutingStatus()
		if len(status) != 1 || status[0].NextRetryAt != first[0].NextRetryAt || status[0].RetryDelaySeconds != 60 {
			t.Fatalf("an unrelated edit changed the recovery of the pending group: %+v, was %+v", status, first)
		}
		for _, g := range a.userRuleSets {
			_, err := g.addDNSAddress([]string{g.Model().Rules[0].Rule}, netip.MustParseAddr("203.0.113.1"), time.Now().Add(time.Minute), false)
			if (err != nil) != (g == set) {
				t.Fatalf("a DNS answer for group %s: %v", g.IDValue(), err)
			}
		}
	}
	checkPending()
	if removed, err := a.RemoveGroupByID(healthy.ID); err != nil || !removed {
		t.Fatalf("a healthy group cannot be removed: %t %v", removed, err)
	}
	checkPending()
	check(a.AddGroup(healthy))
	checkPending()
	viaOther := *healthy
	viaOther.Interface = "mt-vpn1"
	check(a.ReplaceGroups([]*models.Group{direct, broken, &viaOther}))
	checkPending()
	if err := a.ReplaceGroups([]*models.Group{&fewer, &viaOther}); err == nil {
		t.Fatal("an edit of the pending group succeeded without restoring it")
	}
	// A manual save does not wait for the next retry.
	netfilterTools.FakeIPSetErrors(nil)
	check(a.ReplaceGroups([]*models.Group{broken, &viaOther}))
	if status := a.RoutingStatus(); len(status) != 0 {
		t.Fatalf("the group was not restored: %+v", status)
	}
	if _, err := set.addDNSAddress([]string{broken.Rules[0].Rule}, netip.MustParseAddr("203.0.113.1"), time.Now().Add(time.Minute), false); err != nil {
		t.Fatal(err)
	}
	check(checkLeftovers(a))
	check(a.ReplaceGroups(nil))
	check(checkLeftovers(a))
}

// forget makes the contents of a set uncertain, as a failure between the two
// address families does.
func (g *RuleSet) forget() {
	g.locker.Lock()
	defer g.locker.Unlock()
	g.content = nil
}

func subnetGroup(id byte, iface string, addrs ...string) *models.Group {
	g := &models.Group{ID: intID.ID{id}, Interface: iface, Enable: true}
	for i, addr := range addrs {
		g.Rules = append(g.Rules, &models.Rule{ID: intID.ID{id, byte(i)}, Type: models.RuleTypeSubnet, Rule: addr + "/32", Enable: true})
	}
	return g
}

// prepares reports whether an ipset operation adds an address to a new content of
// a group's set, before that is published.
func prepares(g *models.Group, name string, added net.IP) bool {
	return added != nil && strings.Contains(name, g.ID.String()) && isSpare(name)
}

func isSpare(set string) bool { return regexp.MustCompile("_[t-x][46]$").MatchString(set) }

// A set that keeps addresses of a rejected edit must not route them, whatever
// the other sets do with them: neither through its VPN nor past all of them.
func TestRealRuleSetSyncForeignAddresses(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr, own = "198.51.100.1", "198.51.100.2"
	other := subnetGroup(3, "mt-vpn1", "198.51.100.3")
	otherToo := subnetGroup(3, "mt-vpn1", "198.51.100.3", addr)
	for _, test := range []struct {
		name       string
		from, to   string // the address moves between these groups, and also to other
		noFirewall bool
		want       string // the route of the address after the failure
	}{
		{"same VPN before and after", "mt-vpn1", "mt-vpn2", false, "nowhere"},
		{"blocked before", "blackhole", "mt-vpn2", false, "nowhere"},
		{"no VPN", "mt-vpn1", netfilterTools.Direct, false, "mt-vpn1"},
		{"no VPN and no firewall", "mt-vpn1", netfilterTools.Direct, true, "mt-vpn1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			broken := false
			a, firewalls := newStrictApp(t, func() (bool, bool) { return broken && test.noFirewall, false })
			before := []*models.Group{subnetGroup(1, test.from, addr), subnetGroup(2, test.to, own), other}
			after := []*models.Group{subnetGroup(1, test.from), subnetGroup(2, test.to, own, addr), otherToo}
			if err := a.ReplaceGroups(before); err != nil {
				t.Fatal(err)
			}
			// The edit fails at the first group. From then on nothing can be
			// taken from the second one.
			from, to := ipsetOf(before[0]), ipsetOf(before[1])
			fixed := func(set string, added net.IP) bool {
				return set != to && strings.HasPrefix(set, strings.TrimSuffix(to, "4")) || set == to && added == nil
			}
			netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
				broken = broken || set == from
				if set == from || broken && fixed(set, added) {
					return errors.New("injected failure")
				}
				return nil
			})
			if a.ReplaceGroups(after) == nil || !broken {
				t.Fatal("test setup: the edit did not fail")
			}
			if status := a.RoutingStatus(); len(status) != 1 || status[0].ID != before[1].ID {
				t.Fatalf("only the second group should wait: %+v", status)
			}
			if route := firewalls[0].route(t, addr); route != test.want {
				t.Fatalf("the address goes to %s, want %s", route, test.want)
			}
			// A retry that fails must not route it either, not even for a moment.
			netfilterTools.FakeIPSetErrors(func(set string, added net.IP) error {
				if route := firewalls[0].route(t, addr); route != test.want && route != "nowhere" {
					t.Errorf("the address goes to %s during a retry", route)
				}
				if fixed(set, added) {
					return errors.New("injected failure")
				}
				return nil
			})
			if a.retryRoutingRestores(time.Now().Add(time.Hour)) == nil {
				t.Fatal("test setup: the retry did not fail")
			}
			broken = false
			netfilterTools.FakeIPSetErrors(nil)
			if err := a.ReplaceGroups(before); err != nil || len(a.RoutingStatus()) != 0 {
				t.Fatalf("the groups were not restored: %v %+v", err, a.RoutingStatus())
			}
			for _, addr := range []string{addr, own} {
				if route, want := firewalls[0].route(t, addr), wantedRoute(before, addr); route != want && (route != "nowhere" || want != "blackhole") {
					t.Fatalf("%s goes to %s after the recovery, want %s", addr, route, want)
				}
			}
			if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A rollback must not start a group again while a later one, which decides about
// the same address, cannot be filled.
func TestRealRuleSetSyncGroupWaitsForLaterOne(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr = "198.51.100.1"
	a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
	first, last := subnetGroup(1, "mt-vpn2", addr), subnetGroup(2, "mt-vpn1", addr)
	before := []*models.Group{first, last, subnetGroup(3, netfilterTools.Direct, "198.51.100.3")}
	after := []*models.Group{subnetGroup(1, "mt-vpn2", "198.51.100.5"), subnetGroup(2, "mt-vpn1", "198.51.100.6"), subnetGroup(3, netfilterTools.Direct, "198.51.100.4")}
	if err := a.ReplaceGroups(before); err != nil {
		t.Fatal(err)
	}
	// Both VPN groups have lost it when the third one cannot drop its old address.
	added := 0
	netfilterTools.FakeIPSetErrors(func(set string, addr net.IP) error {
		direct := prepares(before[2], set, addr)
		if direct {
			added++
		}
		if direct && added == 3 || added >= 3 && strings.Contains(set, last.ID.String()) {
			return errors.New("injected failure")
		}
		return nil
	})
	if a.ReplaceGroups(after) == nil || added < 3 {
		t.Fatal("test setup: the edit did not fail")
	}
	if route := firewalls[0].route(t, addr); route != "nowhere" {
		t.Fatalf("the address goes to %s before its group is back: %+v", route, a.RoutingStatus())
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
		t.Fatalf("the groups were not restored: %v %+v", err, a.RoutingStatus())
	}
	if route := firewalls[0].route(t, addr); route != "mt-vpn1" {
		t.Fatalf("the address goes to %s after the recovery", route)
	}
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// While a group cannot get its addresses back, an edit of another one must not
// send them to WAN or to a wrong VPN: neither by taking them away from where they
// are held nor by releasing them.
func TestRealRuleSetSyncEditsAroundMissingAddresses(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr, other = "198.51.100.1", "198.51.100.9"
	low, high := subnetGroup(1, "mt-vpn2", addr, "198.51.100.2"), subnetGroup(2, "mt-vpn1", addr)
	exempt := subnetGroup(2, netfilterTools.Direct, addr)
	third := subnetGroup(3, netfilterTools.Direct, "198.51.100.3")
	edited := func(g *models.Group, edit func(*models.Group)) *models.Group {
		next := *g
		next.Rules = slices.Clone(g.Rules)
		edit(&next)
		return &next
	}
	disable := func(g *models.Group) { g.Enable = false }
	rename := func(g *models.Group) { g.Name = "renamed" }
	for _, test := range []struct {
		name     string
		groups   []*models.Group
		rejected bool
		want     string // the route of the address after the edit
	}{
		{"nothing", []*models.Group{low, high, third}, false, "nowhere"},
		{"rename", []*models.Group{edited(low, rename), high, third}, true, "nowhere"},
		{"add a rule", []*models.Group{subnetGroup(1, "mt-vpn2", addr, "198.51.100.2", other), high, third}, true, "nowhere"},
		{"remove", []*models.Group{high, third}, true, "nowhere"},
		{"disable", []*models.Group{edited(low, disable), high, third}, true, "nowhere"},
		{"remove the common rule", []*models.Group{edited(low, func(g *models.Group) { g.Rules = g.Rules[1:] }), high, third}, true, "nowhere"},
		{"change the interface", []*models.Group{edited(low, func(g *models.Group) { g.Interface = "mt-vpn3" }), high, third}, true, "nowhere"},
		{"add before", []*models.Group{low, subnetGroup(4, "mt-vpn2", addr), high, third}, true, "nowhere"},
		// These say who decides about the address instead, or do not touch it.
		{"add after", []*models.Group{low, high, subnetGroup(4, "mt-vpn2", addr), third}, false, "mt-vpn2"},
		{"no VPN", []*models.Group{edited(low, func(g *models.Group) { g.Interface = netfilterTools.Direct }), high, third}, false, "wan"},
		{"swap", []*models.Group{high, low, third}, true, "nowhere"},
		{"remove the other", []*models.Group{low, third}, false, "mt-vpn2"},
		{"remove both", []*models.Group{third}, false, "wan"},
		{"block", []*models.Group{edited(low, func(g *models.Group) { g.Interface = netfilterTools.Blackhole }), high, third}, false, "nowhere"},
		{"unrelated", []*models.Group{low, subnetGroup(4, "mt-vpn1", other), high}, false, "nowhere"},
		{"rename beside no VPN", []*models.Group{edited(low, rename), exempt, third}, true, "nowhere"},
		{"remove beside no VPN", []*models.Group{exempt, third}, true, "nowhere"},
	} {
		t.Run(test.name, func(t *testing.T) {
			netfilterTools.FakeIPSetErrors(nil)
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			before := []*models.Group{low, high, third}
			if slices.Contains(test.groups, exempt) {
				before[1] = exempt
			}
			if err := a.ReplaceGroups(before); err != nil {
				t.Fatal(err)
			}
			// Both groups have lost it when the third one cannot drop its old
			// address, and nothing can be done with the second one any more.
			added := 0
			netfilterTools.FakeIPSetErrors(func(set string, addr net.IP) error {
				last := prepares(third, set, addr)
				if last {
					added++
				}
				if last && added == 3 || added >= 3 && strings.Contains(set, high.ID.String()) {
					return errors.New("injected failure")
				}
				return nil
			})
			if a.ReplaceGroups([]*models.Group{subnetGroup(1, "mt-vpn2", "198.51.100.5"), subnetGroup(2, before[1].Interface, "198.51.100.6"), subnetGroup(3, netfilterTools.Direct, "198.51.100.4")}) == nil || added < 3 {
				t.Fatal("test setup: the edit did not fail")
			}
			if route := firewalls[0].route(t, addr); route != "nowhere" {
				t.Fatalf("test setup: the address goes to %s", route)
			}
			err := a.ReplaceGroups(test.groups)
			if route := firewalls[0].route(t, addr); route != test.want || (err != nil) != test.rejected {
				t.Fatalf("the address goes to %s, want %s; rejected: %t, want %t: %v", route, test.want, err != nil, test.rejected, err)
			}
			netfilterTools.FakeIPSetErrors(nil)
			if err := errors.Join(a.ReplaceGroups(test.groups), checkLeftovers(a)); err != nil || len(a.RoutingStatus()) != 0 {
				t.Fatalf("the edit does not work after the recovery: %v %+v", err, a.RoutingStatus())
			}
			if route, want := firewalls[0].route(t, addr), wantedRoute(test.groups, addr); route != want && (route != "nowhere" || want != "blackhole") {
				t.Fatalf("the address goes to %s after the recovery, want %s", route, want)
			}
			if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A group may have its addresses back, but not its rules in the kernel yet.
func TestRealRuleSetSyncEditsWithoutFirewall(t *testing.T) {
	addVPNs(t)
	const addr = "198.51.100.1"
	low, high, last := subnetGroup(1, "mt-vpn2", addr), subnetGroup(2, "mt-vpn1", addr), subnetGroup(3, "mt-vpn1", "198.51.100.3")
	broken := false
	a, firewalls := newStrictApp(t, func() (bool, bool) { return broken, false })
	if err := a.ReplaceGroups([]*models.Group{low, high, last}); err != nil {
		t.Fatal(err)
	}
	g := a.userRuleSets[0]
	g.forget()
	if err := g.suspend(errors.New("injected failure"), time.Now()); err == nil || firewalls[0].route(t, addr) != "mt-vpn1" {
		t.Fatal("test setup: the first group is not suspended")
	}
	// The firewall stops working after the removal of the second group.
	for _, f := range firewalls {
		f.fail = func() (bool, bool) {
			broken = broken || !slices.ContainsFunc(f.GetRules("mangle", "RB_GROUPS"), func(rule []string) bool {
				return strings.Contains(strings.Join(rule, " "), high.ID.String())
			})
			return broken, false
		}
	}
	if a.ReplaceGroups([]*models.Group{low}) == nil || !broken {
		t.Fatal("test setup: the edit did not fail")
	}
	renamed := *low
	renamed.Name = "renamed"
	for _, groups := range [][]*models.Group{{low, high, last}, {&renamed, high, last}, {high, last}} {
		err := a.ReplaceGroups(groups)
		if route := firewalls[0].route(t, addr); route != "nowhere" || err == nil {
			t.Fatalf("the address goes to %s, want nowhere: %v", route, err)
		}
	}
	for _, f := range firewalls {
		f.fail = func() (bool, bool) { return false, false }
	}
	if err := errors.Join(a.ReplaceGroups([]*models.Group{&renamed, high, last}), checkLeftovers(a)); err != nil || len(a.RoutingStatus()) != 0 {
		t.Fatalf("the edit does not work after the recovery: %v %+v", err, a.RoutingStatus())
	}
	if route := firewalls[0].route(t, addr); route != "mt-vpn1" {
		t.Fatalf("the address goes to %s after the recovery", route)
	}
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// While a failed edit is undone, commits may still fail. A group must not get its
// address back before the rules of the group that decides about it are in the
// kernel again.
func TestRealRuleSetSyncUndoWithoutCommits(t *testing.T) {
	addVPNs(t)
	const addr = "198.51.100.1"
	low, high, last := subnetGroup(1, "mt-vpn1", addr), subnetGroup(2, "mt-vpn2", addr), subnetGroup(3, "mt-vpn1", "198.51.100.3")
	before := []*models.Group{low, high, last}
	after := []*models.Group{subnetGroup(1, "mt-vpn1", "198.51.100.2"), subnetGroup(4, "mt-vpn1", "198.51.100.4")}
	for from := 1; ; from++ {
		commits := 0
		for _, count := range []int{1, 2, 3, 4, 6, 1000} {
			var firewalls []*strictFirewall
			var a *App
			commits = -1 << 30
			check := func() {
				t.Helper()
				if route := firewalls[0].route(t, addr); route != "mt-vpn2" && route != "wan" && route != "nowhere" {
					t.Fatalf("commits %d to %d fail: the address goes to %s at commit %d", from, from+count-1, route, commits)
				}
			}
			a, firewalls = newStrictApp(t, func() (bool, bool) {
				if commits++; commits > 0 {
					check()
				}
				return commits >= from && commits < from+count, false
			})
			if err := a.ReplaceGroups(before); err != nil {
				t.Fatal(err)
			}
			commits = 0
			err := a.ReplaceGroups(after)
			check()
			if (err != nil) != (commits >= from) {
				t.Fatalf("commits %d to %d fail: %v", from, from+count-1, err)
			}
			made := commits
			commits = -1 << 30
			if err := errors.Join(a.reapplyFirewall(), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
			commits = made
		}
		if commits < from {
			return // No commit has failed.
		}
	}
}

// replaceSets replaces the groups, or the subscriptions with the same rules.
func replaceSets(a *App, subscriptions bool, sets ...*models.Group) error {
	if !subscriptions {
		return a.ReplaceGroups(sets)
	}
	var list []*models.Subscription
	for _, g := range sets {
		sub := &models.Subscription{ID: g.ID, Interface: g.Interface, Enable: g.Enable}
		for _, rule := range g.Rules {
			sub.Rules = append(sub.Rules, &models.SubscriptionRule{ID: rule.ID, Type: rule.Type, Rule: rule.Rule, Enable: rule.Enable})
		}
		list = append(list, sub)
	}
	return a.ReplaceSubscriptions(list)
}

// lose takes all addresses from a set, which waits for recovery from then on. It
// cannot be filled again before FakeIPSetErrors(nil), unless it still has some.
func (g *RuleSet) lose(t *testing.T, kept ...addresses) {
	t.Helper()
	err := errors.New("injected failure")
	if err := g.ipset.Flush(); err != nil {
		t.Fatal(err)
	}
	for _, kept := range kept {
		for prefix, until := range kept {
			if err := g.ipset.Add(prefix, until); err != nil {
				t.Fatal(err)
			}
		}
	}
	g.forget()
	netfilterTools.FakeIPSetErrors(func(name string, ip net.IP) error {
		if strings.Contains(name, "_"+g.RuntimeKey()+"_") && (len(kept) == 0 || ip != nil) {
			return err
		}
		return nil
	})
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	_ = g.suspend(err, time.Now())
	g.app.routingRestoresPending.Store(true)
}

// nameGroup has a domain rule for each name.
func (a *App) routeDNSAddress(names []string, ip net.IP, until time.Time) error {
	return a.routeAnswer([]dnsRoute{{names, ip, until}})
}

func nameGroup(id byte, iface string, names ...string) *models.Group {
	g := &models.Group{ID: intID.ID{id}, Interface: iface, Enable: true}
	for i, name := range names {
		g.Rules = append(g.Rules, &models.Rule{ID: intID.ID{id, 100, byte(i)}, Type: models.RuleTypeDomain, Rule: name, Enable: true})
	}
	return g
}

// Other groups hold the address of a group that has lost it. No edit may end that
// sooner, neither with rules for a shorter time nor with another order.
func TestRealRuleSetSyncEditsKeepHolding(t *testing.T) {
	addVPNs(t)
	const addr, other = "198.51.100.1", "198.51.100.2"
	const short, long = "short.example", "long.example"
	type groups = []*models.Group
	lacking, exempt := subnetGroup(9, "mt-vpn1", addr), subnetGroup(9, netfilterTools.Direct, addr)
	block, second, third := subnetGroup(1, netfilterTools.Blackhole, addr), subnetGroup(2, "mt-vpn2", addr), subnetGroup(3, "mt-vpn2", addr)
	first := subnetGroup(4, "mt-vpn1", addr)
	blockNames := func(names ...string) *models.Group { return nameGroup(1, netfilterTools.Blackhole, names...) }
	both := subnetGroup(1, netfilterTools.Blackhole, addr)
	both.Rules = append(both.Rules, blockNames(short).Rules...)
	renamed := blockNames(long)
	renamed.Name = "renamed"
	for _, test := range []struct {
		name          string
		before, after groups
		rejected      bool
		want          string // the route of the address, before the edit if that is rejected
	}{
		{"subnet to name", groups{block, lacking}, groups{blockNames(long), lacking}, true, "nowhere"},
		{"to a shorter name", groups{blockNames(long), lacking}, groups{blockNames(short), lacking}, true, "nowhere"},
		{"without the longer name", groups{blockNames(short, long), lacking}, groups{blockNames(short), lacking}, true, "nowhere"},
		{"without the shorter name", groups{blockNames(short, long), lacking}, groups{blockNames(long), lacking}, false, "nowhere"},
		{"without the name", groups{both, lacking}, groups{block, lacking}, false, "nowhere"},
		{"name to subnet", groups{blockNames(short), lacking}, groups{block, lacking}, false, "nowhere"},
		{"rename", groups{blockNames(long), lacking}, groups{renamed, lacking}, false, "nowhere"},
		{"subnet to name after it", groups{lacking, second}, groups{lacking, nameGroup(2, "mt-vpn2", long)}, true, "mt-vpn2"},

		{"nothing left but no VPN", groups{block, exempt}, groups{exempt}, true, "nowhere"},
		{"VPN left beside no VPN", groups{second, block, exempt}, groups{second, exempt}, true, "nowhere"},
		{"blackhole left beside no VPN", groups{subnetGroup(5, netfilterTools.Blackhole, addr), block, exempt}, groups{subnetGroup(5, netfilterTools.Blackhole, addr), exempt}, true, "nowhere"},

		// A new order waits for every group that lacks addresses, whichever they are.
		{"VPN ahead of a blackhole", groups{second, block, lacking}, groups{block, second, lacking}, true, "nowhere"},
		{"blackhole ahead of VPN", groups{block, second, lacking}, groups{second, block, lacking}, true, "mt-vpn2"},
		{"ahead of another VPN", groups{second, first, lacking}, groups{first, second, lacking}, true, "mt-vpn1"},
		{"ahead of the same VPN", groups{second, third, lacking}, groups{third, second, lacking}, true, "mt-vpn2"},
		{"without the address", groups{subnetGroup(2, "mt-vpn2", other), block, lacking}, groups{block, subnetGroup(2, "mt-vpn2", other), lacking}, true, "nowhere"},
		{"behind it", groups{lacking, second}, groups{second, lacking}, true, "mt-vpn2"},
		{"blackhole behind it", groups{lacking, block}, groups{block, lacking}, true, "nowhere"},
		{"ahead of it", groups{second, lacking}, groups{lacking, second}, true, "mt-vpn2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			ip := net.ParseIP(addr).To4()
			a.recordsCache.AddAddress(short, ip, 100)
			a.recordsCache.AddAddress(long, ip, 1000)
			if err := a.ReplaceGroups(test.before); err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(test.before, func(g *models.Group) bool { return g.ID == lacking.ID })
			a.userRuleSets[i].lose(t)
			err := a.ReplaceGroups(test.after)
			if route := firewalls[0].route(t, addr); route != test.want || (err != nil) != test.rejected {
				t.Fatalf("the address goes to %s, want %s; rejected: %t, want %t: %v", route, test.want, err != nil, test.rejected, err)
			}
			netfilterTools.FakeIPSetErrors(nil)
			if err := errors.Join(a.ReplaceGroups(test.after), checkLeftovers(a)); err != nil || len(a.RoutingStatus()) != 0 {
				t.Fatalf("the edit does not work after the recovery: %v %+v", err, a.RoutingStatus())
			}
			if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A group may still have an address, but not for as long as its rules ask for.
func TestRealRuleSetSyncAddressForShortTime(t *testing.T) {
	addVPNs(t)
	const addr = "198.51.100.1"
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	block, lacking := subnetGroup(1, netfilterTools.Blackhole, addr), subnetGroup(9, "mt-vpn1", addr)
	if err := a.ReplaceGroups([]*models.Group{block, lacking}); err != nil {
		t.Fatal(err)
	}
	a.userRuleSets[1].lose(t, addresses{netip.MustParsePrefix(addr + "/32"): time.Now().Add(100 * time.Second)})
	if err := a.ReplaceGroups([]*models.Group{lacking}); err == nil {
		t.Fatal("the address will be free when its time is over")
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.ReplaceGroups([]*models.Group{lacking}), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// Groups decide before subscriptions, so only the order of the latter matters to
// a set of the other list that has lost the address.
func TestRealRuleSetSyncOrderOfOtherList(t *testing.T) {
	addVPNs(t)
	const addr = "198.51.100.1"
	lacking, low, high := subnetGroup(9, "mt-vpn1", addr), subnetGroup(1, "mt-vpn2", addr), subnetGroup(2, "mt-vpn1", addr)
	for _, subscriptions := range []bool{true, false} {
		a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
		if err := errors.Join(replaceSets(a, subscriptions, low, high), replaceSets(a, !subscriptions, lacking)); err != nil {
			t.Fatal(err)
		}
		for _, g := range a.ruleSetSnapshotLocked() {
			if g.IDValue() == lacking.ID {
				g.lose(t)
			}
		}
		err := replaceSets(a, subscriptions, high, low)
		want := map[bool]string{true: "mt-vpn1", false: "mt-vpn2"}[subscriptions]
		if route := firewalls[0].route(t, addr); route != want || (err != nil) != subscriptions {
			t.Fatalf("subscriptions: %t, the address goes to %s, want %s: %v", subscriptions, route, want, err)
		}
		netfilterTools.FakeIPSetErrors(nil)
		if err := errors.Join(replaceSets(a, subscriptions, high, low), replaceSets(a, true), replaceSets(a, false), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// What a blackhole should block must not get through the VPN of another set.
func TestRealRuleSetSyncLackingBlackhole(t *testing.T) {
	addVPNs(t)
	const addr, own = "198.51.100.1", "198.51.100.2"
	for _, test := range []struct {
		name          string
		iface         string // of the group that has lost the address
		subscriptions bool   // the list of the set that has it too
		after         bool   // the group of the VPN decides before the other one
		waiting       int
		want          string // the route of the address
	}{
		{"group", netfilterTools.Blackhole, false, false, 2, "nowhere"},
		{"subscription", netfilterTools.Blackhole, true, false, 2, "nowhere"},
		{"group after it", netfilterTools.Blackhole, false, true, 1, "mt-vpn2"},
		{"other VPN", "mt-vpn1", false, false, 1, "mt-vpn2"},
	} {
		t.Run(test.name, func(t *testing.T) {
			broken := false
			a, firewalls := newStrictApp(t, func() (bool, bool) { return broken, false })
			lacking, holding, unrelated := subnetGroup(9, test.iface, addr), subnetGroup(1, "mt-vpn2", addr, own), subnetGroup(3, "mt-vpn2", "198.51.100.3")
			groups := []*models.Group{lacking, unrelated}
			var err error
			switch {
			case test.subscriptions:
				err = replaceSets(a, true, holding)
			case test.after:
				groups = append(groups, holding)
			default:
				groups = slices.Insert(groups, 0, holding)
			}
			if err := errors.Join(err, a.ReplaceGroups(groups)); err != nil {
				t.Fatal(err)
			}
			check := func(waiting int, routes map[string]string) {
				t.Helper()
				for addr, want := range routes {
					if route := firewalls[0].route(t, addr); route != want {
						t.Fatalf("%s goes to %s, want %s", addr, route, want)
					}
				}
				if status := a.RoutingStatus(); len(status) != waiting {
					t.Fatalf("%d sets wait, want %d: %+v", len(status), waiting, status)
				}
			}
			a.userRuleSets[slices.Index(groups, lacking)].lose(t)
			for i := range 2 { // The second retry finds the traffic held.
				broken = i == 0
				if a.retryRoutingRestores(time.Now().Add(time.Duration(i+1)*time.Hour)) == nil {
					t.Fatal("test setup: the retry did not fail")
				}
				check(test.waiting, map[string]string{addr: test.want, own: test.want, "198.51.100.3": "mt-vpn2"})
				if held := test.waiting > 1; a.firewallDirty.Load() != held {
					t.Fatalf("a repair of the firewall is due: %t, want %t", !held, held)
				}
			}
			if err := a.reapplyFirewall(); err != nil {
				t.Fatal(err)
			}
			// Without the blackhole the address is no longer blocked.
			groups = slices.DeleteFunc(groups, func(g *models.Group) bool { return g == lacking })
			if err := a.ReplaceGroups(groups); err != nil {
				t.Fatal(err)
			}
			check(0, map[string]string{addr: "mt-vpn2", own: "mt-vpn2"})
			netfilterTools.FakeIPSetErrors(nil)
			if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// Another name may lead to an address of a group that has lost it.
func TestRealRuleSetSyncDNSOfLackingGroup(t *testing.T) {
	addVPNs(t)
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	known, learned, free := net.IPv4(198, 51, 100, 1).To4(), net.IPv4(198, 51, 100, 2).To4(), net.IPv4(198, 51, 100, 3).To4()
	ask := func(name string, ip net.IP) error {
		return a.routeDNSAddress([]string{name}, ip, a.recordsCache.AddAddress(name, ip, 100))
	}
	const own, other, shared = "own.example", "other.example", "shared.example"
	lacking, healthy := nameGroup(9, "mt-vpn1", own), nameGroup(1, "mt-vpn2", shared)
	holding := nameGroup(2, netfilterTools.Blackhole, "held.example")
	if err := errors.Join(a.ReplaceGroups([]*models.Group{holding, healthy, lacking}), ask(own, known), ask(other, known), ask("held.example", known)); err != nil {
		t.Fatal(err)
	}
	a.userRuleSets[2].lose(t)
	if ask(own, learned) == nil {
		t.Fatal("test setup: the group answers DNS")
	}
	for _, ip := range []net.IP{known, learned} {
		for _, name := range []string{other, shared} {
			if err := ask(name, ip); err == nil {
				t.Fatalf("%s has got %s, which has no route", name, ip)
			}
		}
	}
	if present, err := a.userRuleSets[1].contents(); err != nil || len(present) != 0 {
		t.Fatalf("the healthy group has got addresses of the other one: %v %v", present, err)
	}
	// A group that has the address goes on holding it.
	held := netip.MustParsePrefix("198.51.100.1/32")
	until := time.Now().Add(1000 * time.Second)
	if err := a.routeDNSAddress([]string{"held.example"}, known, until); err == nil {
		t.Fatal("an address without a route has passed")
	}
	if present, err := a.userRuleSets[0].contents(); err != nil || !present.has(held, until) {
		t.Fatalf("a DNS answer did not extend the time of an address that has to be held: %v %v", present, err)
	}
	if err := errors.Join(ask(other, free), ask(shared, free)); err != nil {
		t.Fatalf("an unrelated address: %v", err)
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := errors.Join(a.retryRoutingRestores(time.Now().Add(time.Hour)), ask(other, known), ask(shared, learned),
		a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// A subscription and a group may have the same address, so one of them must not
// release or lose it as long as the other one lacks it.
func TestRealRuleSetSyncListsWaitForEachOther(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr = "198.51.100.1"
	injected := errors.New("injected failure")
	for _, test := range []struct {
		name          string
		subscriptions bool // which of the lists has the set that lacks the address
		addrs         []string
	}{
		{"subscription must not release it", false, []string{addr, "198.51.100.2"}},
		{"group must not lose it", true, []string{"198.51.100.2"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			netfilterTools.FakeIPSetErrors(nil)
			a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
			check := func(want string, waiting int, err error) {
				t.Helper()
				if route := firewalls[0].route(t, addr); route != want || len(a.RoutingStatus()) != waiting || err != nil {
					t.Fatalf("the address goes to %s, want %s: %v %+v", route, want, err, a.RoutingStatus())
				}
			}
			lacking, other := subnetGroup(1, "mt-vpn1", addr), subnetGroup(2, "mt-vpn1", "198.51.100.3", "198.51.100.4")
			holding := subnetGroup(5, "mt-vpn2", test.addrs...)
			check("mt-vpn1", 0, errors.Join(replaceSets(a, test.subscriptions, lacking, other), replaceSets(a, !test.subscriptions, holding)))
			// One set holds its traffic and has the address, needed or not.
			g := a.userRuleSets[0]
			if !test.subscriptions {
				g = a.subscriptionRuleSets[0]
			}
			g.forget()
			if err := g.ipset.Add(netip.MustParsePrefix(addr+"/32"), time.Time{}); err != nil {
				t.Fatal(err)
			}
			_ = g.suspend(injected, time.Now())
			a.routingRestoresPending.Store(true)
			// The other one loses it in an edit that fails afterwards.
			added := 0
			netfilterTools.FakeIPSetErrors(func(name string, addr net.IP) error {
				last := prepares(other, name, addr)
				if last {
					added++
				}
				if last && added == 4 || added >= 4 && strings.Contains(name, lacking.ID.String()) {
					return injected
				}
				return nil
			})
			if replaceSets(a, test.subscriptions, subnetGroup(1, "mt-vpn1", "198.51.100.6"), subnetGroup(2, "mt-vpn1", "198.51.100.5")) == nil || added < 4 {
				t.Fatal("test setup: the edit did not fail")
			}
			check("nowhere", 2, nil)
			if a.retryRoutingRestores(time.Now().Add(time.Hour)) == nil {
				t.Fatal("test setup: the retry did not fail")
			}
			check("nowhere", 2, nil)
			renamed := *holding
			renamed.Interface = "mt-vpn1"
			for _, next := range [][]*models.Group{nil, {&renamed}} {
				if replaceSets(a, !test.subscriptions, next...) == nil {
					t.Fatal("an edit of the set that holds the address was not rejected")
				}
				check("nowhere", 2, nil)
			}
			// One retry is enough for both, whichever has to be first.
			netfilterTools.FakeIPSetErrors(nil)
			check("mt-vpn1", 0, a.retryRoutingRestores(time.Now().Add(24*time.Hour)))
			if err := errors.Join(replaceSets(a, true), replaceSets(a, false), checkLeftovers(a)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// A failed reload returns the subscriptions to their settings, but one of them may
// have to hold an address until the group that lost it has it back.
func TestRealRuleSetSyncReloadReturnsSubscriptions(t *testing.T) {
	addVPNs(t)
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	const addr = "198.51.100.1"
	a, firewalls := newStrictApp(t, func() (bool, bool) { return false, false })
	a.ready.Store(true)
	group, other := subnetGroup(1, "mt-vpn1", addr), subnetGroup(2, "mt-vpn1", "198.51.100.3", "198.51.100.4")
	sub := &models.Subscription{ID: intID.ID{5}, Interface: "mt-vpn2", Enable: true, Rules: []*models.SubscriptionRule{
		{ID: intID.ID{6}, Type: models.RuleTypeSubnet, Rule: "198.51.100.2/32", Enable: true},
	}}
	if err := errors.Join(a.ReplaceGroups([]*models.Group{group, other}), a.AddSubscription(sub)); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filename, []byte(`configVersion: 0.7.0
subscriptions:
  - {id: '05000000', interface: mt-vpn2, enable: true, rules: [{id: '06000000', type: subnet, rule: 198.51.100.1/32, enable: true}]}
groups:
  - {id: '01000000', interface: mt-vpn1, enable: true, rules: [{id: '01000000', type: subnet, rule: 198.51.100.6/32, enable: true}]}
  - {id: '02000000', interface: mt-vpn1, enable: true, rules: [{id: '02000000', type: subnet, rule: 198.51.100.5/32, enable: true}]}
`), 0600); err != nil {
		t.Fatal(err)
	}
	// The first group has lost it when the other one cannot drop its old address.
	added := 0
	netfilterTools.FakeIPSetErrors(func(name string, addr net.IP) error {
		last := prepares(other, name, addr)
		if last {
			added++
		}
		if last && added == 4 || added >= 4 && strings.Contains(name, "_"+group.ID.String()+"_") {
			return errors.New("injected failure")
		}
		return nil
	})
	if a.loadConfig(filename) == nil || added < 4 {
		t.Fatal("test setup: the reload did not fail")
	}
	if route := firewalls[0].route(t, addr); route != "nowhere" || len(a.RoutingStatus()) != 2 {
		t.Fatalf("the address goes to %s, want nowhere: %+v", route, a.RoutingStatus())
	}
	if rules := a.subscriptionRuleSets[0].RuleModels(); a.subscriptions[0] != sub || len(rules) != 1 || rules[0].Rule != sub.Rules[0].Rule {
		t.Fatalf("the subscription did not get its settings back: %+v", rules)
	}
	netfilterTools.FakeIPSetErrors(nil)
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
		t.Fatalf("not everything was restored: %v %+v", err, a.RoutingStatus())
	}
	for addr, want := range map[string]string{addr: "mt-vpn1", "198.51.100.2": "mt-vpn2", "198.51.100.4": "mt-vpn1"} {
		if route := firewalls[0].route(t, addr); route != want {
			t.Fatalf("%s goes to %s after the recovery, want %s", addr, route, want)
		}
	}
	if err := errors.Join(a.loadConfig(filename), a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// Groups and subscriptions wait for their own time. Within a list sets may need
// each other, so all are tried when one is due, but that delays none of them.
func TestRealRuleSetSyncRetriesKeepTheirTime(t *testing.T) {
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	if err := a.ReplaceGroups([]*models.Group{subnetGroup(1, "mt-vpn1", "198.51.100.1"), subnetGroup(2, "mt-vpn2", "198.51.100.2")}); err != nil {
		t.Fatal(err)
	}
	if err := a.AddSubscription(&models.Subscription{ID: intID.ID{3}, Interface: "mt-vpn1", Enable: true, Rules: []*models.SubscriptionRule{
		{ID: intID.ID{4}, Type: models.RuleTypeSubnet, Rule: "198.51.100.3/32", Enable: true},
	}}); err != nil {
		t.Fatal(err)
	}
	netfilterTools.FakeIPSetErrors(func(string, net.IP) error { return errors.New("injected failure") })
	start := time.Now()
	soon, late, subscription := a.userRuleSets[0], a.userRuleSets[1], a.subscriptionRuleSets[0]
	for g, failures := range map[*RuleSet]int{soon: 1, late: 4, subscription: 4} {
		g.forget()
		for range failures {
			g.recordRestoreFailure(errors.New("the set could not be filled"), start)
		}
	}
	expect := func(g *RuleSet, delay, next time.Duration) {
		t.Helper()
		if state := g.restoreState.Load(); state == nil || state.delay != delay || !state.next.Equal(start.Add(next)) {
			t.Fatalf("%s: %+v, want a delay of %v until %v", g.RuntimeKey(), state, delay, start.Add(next))
		}
	}
	untouched := subscription.restoreState.Load()
	if a.retryRoutingRestores(start.Add(time.Minute)) == nil {
		t.Fatal("test setup: the retry did not fail")
	}
	expect(soon, 2*time.Minute, 3*time.Minute)
	expect(late, 8*time.Minute, 8*time.Minute)
	if subscription.restoreState.Load() != untouched {
		t.Fatal("a group that was due caused an attempt for a subscription")
	}
	if a.retryRoutingRestores(start.Add(8*time.Minute)) == nil {
		t.Fatal("test setup: the retry did not fail")
	}
	expect(late, 15*time.Minute, 23*time.Minute)
	expect(subscription, 15*time.Minute, 23*time.Minute)
	netfilterTools.FakeIPSetErrors(nil)
	if err := a.retryRoutingRestores(start.Add(time.Hour)); err != nil || a.routingRestoresPending.Load() {
		t.Fatalf("not everything was restored: %v", err)
	}
	if err := errors.Join(a.ReplaceGroups(nil), a.ReplaceSubscriptions(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// The event loop repeats firewall work a second after it has failed. Any other
// failure must wait for the next retry, or it would load the router all the time.
func TestRealRuleSetSyncRetriesSoonOnlyForFirewall(t *testing.T) {
	t.Cleanup(func() { netfilterTools.FakeIPSetErrors(nil) })
	noFirewall, noIPSet, attempts := 0, false, 0
	a, _ := newStrictApp(t, func() (bool, bool) { noFirewall--; return noFirewall >= 0, false })
	netfilterTools.FakeIPSetErrors(func(string, net.IP) error {
		if attempts++; noIPSet {
			return errors.New("injected failure")
		}
		return nil
	})
	group := siteGroup(1, "mt-vpn1", true)
	fewer := *group
	fewer.Rules = fewer.Rules[:2]
	if err := a.ReplaceGroups([]*models.Group{group}); err != nil {
		t.Fatal(err)
	}
	soon := func() (rounds int) {
		for ; a.firewallDirty.Load() && rounds < 10; rounds++ {
			_ = a.resyncNetworkState()
		}
		return rounds
	}

	noIPSet = true
	a.userRuleSets[0].forget()
	if a.ReplaceGroups([]*models.Group{&fewer}) == nil || len(a.RoutingStatus()) != 1 {
		t.Fatal("test setup: the group is not suspended")
	}
	later := time.Now()
	for range 3 {
		attempts = 0
		if rounds := soon(); rounds != 0 || attempts != 0 {
			t.Fatalf("a broken ipset was tried again at once: %d checks, %d operations", rounds, attempts)
		}
		later = later.Add(time.Hour)
		if a.retryRoutingRestores(later) == nil {
			t.Fatal("test setup: the retry did not fail")
		}
	}
	// A repair of the firewall for another reason tries the group with it, but
	// only once.
	a.repairFirewall()
	if rounds := soon(); rounds != 1 || len(a.RoutingStatus()) != 1 {
		t.Fatalf("%d checks after a firewall repair, want 1", rounds)
	}
	noIPSet = false
	if err := a.retryRoutingRestores(later.Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
		t.Fatalf("the group was not restored: %v", err)
	}

	// However long the firewall fails, the group is back soon after it works.
	moved := *group
	moved.Interface = "mt-vpn2"
	for failures := 1; failures < 12; failures++ {
		noFirewall = failures
		if a.ReplaceGroups([]*models.Group{&moved}) == nil {
			t.Fatal("test setup: the edit did not fail")
		}
		for range failures + 1 {
			_ = a.resyncNetworkState()
		}
		if a.firewallDirty.Load() || len(a.RoutingStatus()) != 0 {
			t.Fatalf("%d failed commits: the group is not restored: %+v", failures, a.RoutingStatus())
		}
	}
	if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// One group that waits for recovery must not make DNS read all others: on a
// router that takes time, and a failure would reject sites of nobody.
func TestRealRuleSetSyncPendingGroupLeavesOthersUnread(t *testing.T) {
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	own := func(id byte) *models.Group {
		g := siteGroup(id, "mt-vpn1", true)
		g.Rules = g.Rules[:2]
		return g
	}
	pending, healthy := own(1), own(2)
	check(a.ReplaceGroups([]*models.Group{pending, healthy}))
	g := a.userRuleSets[0]
	g.locker.Lock()
	g.recordRestoreFailure(errors.New("the set could not be filled"), time.Now())
	g.locker.Unlock()
	ask := func(last byte) error {
		return a.routeDNSAddress([]string{"other.example"}, net.IPv4(198, 51, 100, last).To4(), time.Now().Add(time.Minute))
	}
	name := ipsetOf(healthy)
	runIPSet(t, "rename", name, "saved")
	runIPSet(t, "create", name, "list:set") // It cannot be asked for an address.
	if _, err := a.userRuleSets[1].contains(netip.MustParseAddr("198.51.100.9")); err == nil {
		t.Fatal("test setup: the healthy set can be read")
	}
	if err := ask(9); err != nil {
		t.Fatalf("an address of no group was rejected: %v", err)
	}
	if err := ask(1); err == nil {
		t.Fatal("an address of the suspended group passed")
	}
	runIPSet(t, "destroy", name)
	runIPSet(t, "rename", "saved", name)
	// A save restores the group, and nothing is left to check.
	renamed := *healthy
	renamed.Name = "renamed"
	check(a.ReplaceGroups([]*models.Group{pending, &renamed}))
	if a.routingRestoresPending.Load() || a.routingOrderPending.Load() || len(a.RoutingStatus()) != 0 {
		t.Fatal("DNS still checks every address after the recovery")
	}
	check(ask(1))
	check(errors.Join(checkLeftovers(a), a.ReplaceGroups(nil), checkLeftovers(a)))
}

func runIPSet(t *testing.T, args ...string) {
	t.Helper()
	if out, err := exec.Command("ipset", args...).CombinedOutput(); err != nil {
		t.Fatalf("ipset %v: %v %s", args, err, out)
	}
}

// A group that could be neither added nor cleaned up is not in the list any
// more, but what it left in the kernel must not stay there or pile up.
func TestRealRuleSetSyncFailedAdditions(t *testing.T) {
	// The first commit with a group leaves its mangle rules, then none succeeds.
	// Its ipset is in use from then on.
	var adding, started *models.Group
	a, _ := newStrictApp(t, func() (bool, bool) {
		if adding == nil || exec.Command("ipset", "add", "busy", ipsetOf(adding), "-exist").Run() != nil {
			return false, false
		}
		first := started != adding
		started = adding
		return true, first
	})
	runIPSet(t, "create", "busy", "list:set")
	groups := []*models.Group{siteGroup(1, "mt-vpn1", true), siteGroup(2, "mt-vpn1", true), siteGroup(3, netfilterTools.Direct, true)}
	for _, adding = range groups {
		if err := a.AddGroup(adding); err == nil {
			t.Fatal("test setup: the addition did not fail")
		}
	}
	adding = nil
	if len(a.UserGroups()) != 0 || len(a.RoutingStatus()) != 0 {
		t.Fatalf("a group that was not added is shown: %+v", a.RoutingStatus())
	}
	if checkLeftovers(a) == nil || len(a.droppedRuleSets) != len(groups) {
		t.Fatal("test setup: nothing was left behind")
	}
	for _, g := range a.droppedRuleSets {
		if found, err := g.contains(netip.MustParseAddr("192.0.2.1")); found || err != nil {
			t.Fatalf("the rest of group %s still routes its subnet: %v", g.IDValue(), err)
		}
	}
	if err := a.retryRoutingRestores(time.Now()); err != nil || len(a.droppedRuleSets) != len(groups) {
		t.Fatalf("the cleanup ignored its delay: %v", err)
	}
	// A group with the same names cannot start before the old rules are gone.
	// The ipsets are still in use after that, but can be taken over.
	if err := a.AddGroup(groups[0]); err != nil || len(a.droppedRuleSets) != 0 || a.routingRestoresPending.Load() || !hasSubnet(a.userRuleSets[0]) {
		t.Fatalf("a group was not added again: %v, waiting %d", err, len(a.droppedRuleSets))
	}
	if err := a.nfHelper.DestroyUnusedIPSets(); err == nil || checkLeftovers(a) == nil {
		t.Fatal("test setup: the ipsets are not in use")
	}
	runIPSet(t, "destroy", "busy")
	if err := errors.Join(a.nfHelper.DestroyUnusedIPSets(), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(a.ReplaceGroups(groups), checkLeftovers(a), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// Two groups with one mark and table would use the VPN of the last one.
func TestRealRuleSetSyncMarksStayReserved(t *testing.T) {
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	if err := a.AddGroup(siteGroup(1, "mt-vpn1", true)); err != nil {
		t.Fatal(err)
	}
	// The firmware removes the rules and routes of the first group.
	for _, proto := range ipProtocols() {
		rules, err := netlink.RuleList(familyOf(proto))
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range rules {
			if rule.Mark < a.nfHelper.StartIdx {
				continue
			}
			rule.Family = familyOf(proto)
			routes, err := netlink.RouteListFiltered(rule.Family, &netlink.Route{Table: rule.Table}, netlink.RT_FILTER_TABLE)
			if err != nil {
				t.Fatal(err)
			}
			for _, route := range routes {
				if err := netlink.RouteDel(&route); err != nil {
					t.Fatal(err)
				}
			}
			if err := netlink.RuleDel(&rule); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := a.AddGroup(siteGroup(2, "mt-vpn2", true)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(a.applyNetworkChanges(nil), checkLeftovers(a), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// A set waiting for recovery may be empty. Changing its interface fills it.
func TestRealRuleSetSyncPendingGroupChangesInterface(t *testing.T) {
	for _, change := range [][2]string{
		{netfilterTools.Direct, "mt-vpn1"}, {"mt-vpn1", netfilterTools.Direct}, {"mt-vpn1", "mt-vpn2"},
	} {
		a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
		if err := a.AddGroup(siteGroup(1, change[0], true)); err != nil {
			t.Fatal(err)
		}
		g := a.userRuleSets[0]
		runIPSet(t, "flush", ipsetOf(g.Model()))
		g.locker.Lock()
		g.recordRestoreFailure(errors.New("the set could not be filled"), time.Now())
		g.locker.Unlock()
		if hasSubnet(g) || len(a.RoutingStatus()) != 1 {
			t.Fatal("test setup: the group is not waiting for recovery")
		}
		if err := a.ReplaceGroups([]*models.Group{siteGroup(1, change[1], true)}); err != nil {
			t.Fatal(err)
		}
		if !hasSubnet(g) || len(a.RoutingStatus()) != 0 {
			t.Fatalf("%v: subnet in the set: %t, waiting: %+v", change, hasSubnet(g), a.RoutingStatus())
		}
		if err := errors.Join(a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
			t.Fatal(err)
		}
	}
}

// A temporary set that is still in use must not cost a group its own set,
// neither when the group is removed nor when that is undone.
func TestRealRuleSetSyncBusyTemporarySet(t *testing.T) {
	calls, from := 0, 0
	a, firewalls := newStrictApp(t, func() (bool, bool) { calls++; return calls == from, false })
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("commit %d failed: %v", from, err)
		}
	}
	groups := []*models.Group{siteGroup(1, "mt-vpn1", true), siteGroup(2, "mt-vpn2", true)}
	for start := 0; start <= 6; start++ {
		from = 0
		check(a.ReplaceGroups(groups))
		set := a.userRuleSets[0]
		busy := "rb_" + set.RuntimeKey() + "_t4"
		runIPSet(t, "create", busy, "hash:net")
		runIPSet(t, "create", "busy", "list:set")
		runIPSet(t, "add", "busy", busy)
		calls, from = 0, start
		if err := a.ReplaceGroups([]*models.Group{groups[1]}); err == nil {
			if len(a.UserGroups()) != 1 {
				t.Fatal("the group was not removed")
			}
		} else if start == 0 {
			t.Fatalf("a temporary set prevented the removal: %v", err)
		}
		from = 0
		check(a.commitIPTables())
		for _, g := range a.userRuleSets {
			if !firewalls[0].routes(g) || !hasSubnet(g) {
				t.Fatalf("commit %d failed: group %s is not protected: %+v", start, g.IDValue(), a.RoutingStatus())
			}
		}
		runIPSet(t, "destroy", "busy")
		check(a.retryRoutingRestores(time.Now().Add(time.Hour)))
		check(a.nfHelper.DestroyUnusedIPSets())
		_ = exec.Command("ipset", "destroy", busy).Run() // An edit may not have needed it.
		check(checkLeftovers(a))
		check(a.ReplaceGroups(nil))
		check(checkLeftovers(a))
	}
}

// Without a free number an addition fails instead of sharing one.
func TestRealRuleSetSyncMarksRunOut(t *testing.T) {
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	a.nfHelper.StartIdx = 0x7ffffffd // The last two.
	first, second, third := siteGroup(1, "mt-vpn1", true), siteGroup(2, "mt-vpn2", true), siteGroup(3, "mt-vpn1", true)
	if err := errors.Join(a.AddGroup(first), a.AddGroup(second), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
	if err := a.AddGroup(third); err == nil || len(a.UserGroups()) != 2 {
		t.Fatalf("a third group was added: %v", err)
	}
	if err := errors.Join(checkLeftovers(a), a.ReplaceGroups([]*models.Group{second}), a.AddGroup(third), checkLeftovers(a), a.ReplaceGroups(nil), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}

// Lists of subnets have no names, but their order decides just the same.
func TestRealRuleSetSyncSubscriptionOrder(t *testing.T) {
	failing, commits := false, 0
	a, _ := newStrictApp(t, func() (bool, bool) { commits++; return failing, commits == 1 })
	list := func(id byte, iface, subnet string) *models.Subscription {
		return &models.Subscription{ID: intID.ID{id}, Interface: iface, Enable: true, Rules: []*models.SubscriptionRule{
			{ID: intID.ID{id, 1}, Type: models.RuleTypeSubnet, Rule: subnet, Enable: true},
		}}
	}
	set := func(next ...*models.Subscription) error {
		a.subscriptionSyncMu.Lock()
		defer a.subscriptionSyncMu.Unlock()
		a.stateMu.Lock()
		defer a.stateMu.Unlock()
		_, err := a.setSubscriptionsLocked(next)
		return err
	}
	ask := func(last byte) error {
		return a.routeDNSAddress([]string{"other.example"}, net.IPv4(192, 0, 2, last).To4(), time.Now().Add(time.Minute))
	}
	wide, narrow := list(1, "mt-vpn1", "192.0.2.0/24"), list(2, "mt-vpn2", "192.0.2.0/25")
	if err := errors.Join(set(wide, narrow), ask(1), ask(200)); err != nil {
		t.Fatal(err)
	}
	failing, commits = true, 0 // The new order gets into the kernel, the old one does not.
	if err := set(narrow, wide); err == nil {
		t.Fatal("test setup: the edit did not fail")
	}
	if err := ask(1); err == nil {
		t.Fatal("a DNS answer passed in spite of the wrong order")
	}
	if err := ask(200); err != nil {
		t.Fatalf("an address of one list does not depend on the order: %v", err)
	}
	failing = false
	if err := errors.Join(a.reapplyFirewall(), ask(1), set(), checkLeftovers(a)); err != nil {
		t.Fatal(err)
	}
}
