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

var markPattern = regexp.MustCompile(`(--set-mark|--mark) \S+`)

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

func siteGroup(id byte, iface string, enable bool) *models.Group {
	return &models.Group{ID: intID.ID{id}, Interface: iface, Enable: enable, Rules: []*models.Rule{
		{ID: intID.ID{id, 1}, Type: models.RuleTypeDomain, Rule: fmt.Sprintf("site%d.example", id), Enable: true},
		{ID: intID.ID{id, 2}, Type: models.RuleTypeSubnet, Rule: fmt.Sprintf("198.51.100.%d/32", id), Enable: true},
		{ID: intID.ID{id, 3}, Type: models.RuleTypeDomain, Rule: "shared.example", Enable: true},
	}}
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
	vpn1, vpn2, direct, off := group(1, "mt-vpn1", true), group(2, "mt-vpn2", true), group(3, netfilterTools.Direct, true), group(4, "mt-vpn1", false)
	added := group(5, "mt-vpn2", true)
	before := []*models.Group{vpn1, vpn2, direct, off}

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
		{"from direct", []*models.Group{vpn1, vpn2, via(direct, "mt-vpn1"), off}, nil},
		{"interface and rules", []*models.Group{via(fewer(vpn1), "mt-vpn2"), fewer(vpn2), direct, off}, nil},
		{"add, disable and remove", []*models.Group{added, disable(vpn2), direct, off}, nil},
		{"everything", []*models.Group{via(direct, "mt-vpn2"), added, via(fewer(vpn2), netfilterTools.Direct)}, nil},
	} {
		t.Run(edit.name, func(t *testing.T) {
			calls, from, count, partial := 0, 0, 0, false
			ask := func() {} // clients also ask while an edit is running
			a, firewalls := newStrictApp(t, func() (bool, bool) {
				ask()
				calls++
				return calls >= from && calls < from+count, partial && calls == from
			})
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
			check(apply(a))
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
						for _, g := range a.userRuleSets {
							if !g.locker.TryLock() {
								continue // An answer would have to wait.
							}
							g.locker.Unlock()
							matched, err := g.addDNSAddress([]string{g.Model().Rules[0].Rule}, net.IPv4(203, 0, 113, 9).To4(), 60)
							for _, f := range firewalls {
								if matched && err == nil && !f.routes(g) {
									t.Fatalf("commits %d+%d failed (partial=%t): during commit %d a DNS answer for group %s passed without its rules", start, length, partial, calls+1, g.IDValue())
								}
							}
						}
					}
					err := apply(a)
					ask, count = func() {}, 0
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
							matched, err := g.addDNSAddress([]string{g.Model().Rules[0].Rule}, net.IPv4(203, 0, 113, byte(i+1)).To4(), 60)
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
					// This site is in all groups, so their order decides on its route.
					checkOrder := func(when string) error {
						t.Helper()
						err := a.routeDNSAddress([]string{"shared.example"}, net.IPv4(203, 0, 113, 100).To4(), 60)
						for family, rules := range state() {
							order := func(rules []string) []string {
								return slices.DeleteFunc(slices.Clone(rules), func(line string) bool { return !strings.Contains(line, "-A RB_GROUPS ") })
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
						// An exemption that might still be there must not get new members.
						if !hasSubnet(g) && g.staleLink == nil {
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
									if i := slices.Index(rule, "--set-mark"); i >= 0 && !markIsRouted(t, f.Proto(), rule[i+1]) {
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

// routes reports whether the traffic of the group gets its own route.
func (f *strictFirewall) routes(g *RuleSet) bool {
	uses := func(chain string) bool {
		return slices.ContainsFunc(f.GetRules("mangle", chain), func(rule []string) bool {
			return slices.ContainsFunc(rule, func(s string) bool { return strings.HasPrefix(s, "rb_"+g.RuntimeKey()+"_") })
		})
	}
	if isDirect(g.RouteInterface()) {
		return uses("RB_ROUTE")
	}
	return !uses("RB_ROUTE") && uses("RB_GROUPS") && len(f.GetRules("mangle", "RB_"+g.RuntimeKey())) == 2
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

func familyOf(proto iptables.Protocol) int {
	if proto == iptables.ProtocolIPv6 {
		return unix.AF_INET6
	}
	return unix.AF_INET
}

func markIsRouted(t *testing.T, proto iptables.Protocol, value string) bool {
	t.Helper()
	family := familyOf(proto)
	mark, err := strconv.Atoi(value)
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
	ipset := func(args ...string) { t.Helper(); runIPSet(t, args...) }
	a, _ := newStrictApp(t, func() (bool, bool) { return false, false })
	broken, healthy, direct := siteGroup(1, "mt-vpn1", true), siteGroup(2, "mt-vpn2", true), siteGroup(3, netfilterTools.Direct, true)
	check(a.ReplaceGroups([]*models.Group{broken, healthy, direct}))
	set := a.userRuleSets[0]
	// Replace cannot recreate a temporary set that is in use.
	busy := "rb_" + set.RuntimeKey() + "_t4"
	ipset("create", busy, "hash:net")
	ipset("create", "busy", "list:set")
	ipset("add", "busy", busy)
	fewer := *broken
	fewer.Rules = fewer.Rules[:1]
	if err := a.ReplaceGroups([]*models.Group{&fewer, healthy, direct}); err == nil {
		t.Fatal("test setup: the edit did not fail")
	}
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
			_, err := g.addDNSAddress([]string{g.Model().Rules[0].Rule}, net.IPv4(203, 0, 113, 1).To4(), 60)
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
	ipset("destroy", "busy")
	check(a.ReplaceGroups([]*models.Group{broken, &viaOther}))
	if status := a.RoutingStatus(); len(status) != 0 {
		t.Fatalf("the group was not restored: %+v", status)
	}
	if _, err := set.addDNSAddress([]string{broken.Rules[0].Rule}, net.IPv4(203, 0, 113, 1).To4(), 60); err != nil {
		t.Fatal(err)
	}
	check(checkLeftovers(a))
	check(a.ReplaceGroups(nil))
	check(checkLeftovers(a))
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
	var adding *models.Group // its commit fails, and its ipset is in use by then
	a, _ := newStrictApp(t, func() (bool, bool) {
		if adding == nil {
			return false, false
		}
		runIPSet(t, "add", "busy", "rb_"+adding.ID.String()+"_4", "-exist")
		return true, false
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
	if checkLeftovers(a) == nil {
		t.Fatal("test setup: nothing was left behind")
	}
	// The old and the new set would share their names.
	for _, add := range []func() error{
		func() error { return a.AddGroup(groups[0]) },
		func() error { return a.ReplaceGroups(groups[:1]) },
	} {
		if err := add(); err == nil || len(a.UserGroups()) != 0 || len(a.droppedRuleSets) != 3 {
			t.Fatalf("a group was added over the rest of the previous one: %v, waiting %d", err, len(a.droppedRuleSets))
		}
	}
	if err := a.retryRoutingRestores(time.Now()); err != nil {
		t.Fatalf("the cleanup ignored its delay: %v", err)
	}
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err == nil || len(a.droppedRuleSets) != 3 {
		t.Fatalf("an unfinished cleanup was forgotten: %v", err)
	}
	runIPSet(t, "destroy", "busy")
	// Adding the same group again does not wait for the retry.
	if err := a.AddGroup(groups[1]); err != nil {
		t.Fatal(err)
	}
	if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.droppedRuleSets) != 0 || a.routingRestoresPending.Load() {
		t.Fatalf("the cleanup did not finish: %v", err)
	}
	if err := checkLeftovers(a); err != nil {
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
		runIPSet(t, "flush", "rb_"+g.RuntimeKey()+"_4")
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
