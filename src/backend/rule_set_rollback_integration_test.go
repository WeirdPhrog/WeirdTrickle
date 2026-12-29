//go:build integration && linux

package magitrickle

import (
	"errors"
	"fmt"
	"net"
	"os"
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
// matches on missing sets. A rejected or failed commit changes nothing.
type strictFirewall struct {
	*iptables.FakeIPTables
	fail func() bool
}

func (f *strictFirewall) Restore(data []byte) error {
	if f.fail() {
		return errors.New("injected failure")
	}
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
	protocols := []iptables.Protocol{iptables.ProtocolIPv4}
	if _, err := os.Stat("/proc/net/if_inet6"); err == nil {
		protocols = append(protocols, iptables.ProtocolIPv6)
	}
	group := func(id byte, iface string, enable bool) *models.Group {
		return &models.Group{ID: intID.ID{id}, Interface: iface, Enable: enable, Rules: []*models.Rule{
			{ID: intID.ID{id, 1}, Type: models.RuleTypeDomain, Rule: fmt.Sprintf("site%d.example", id), Enable: true},
			{ID: intID.ID{id, 2}, Type: models.RuleTypeSubnet, Rule: fmt.Sprintf("198.51.100.%d/32", id), Enable: true},
		}}
	}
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
			calls, from, count := 0, 0, 0
			var firewalls []*strictFirewall
			nh := &netfilterTools.Helper{ChainPrefix: "RB_", IpsetPrefix: "rb_", StartIdx: 30000}
			nh.FakeEgressGuard("raw_out")
			a := &App{config: constant.DefaultAppConfig, nfHelper: nh}
			for _, proto := range protocols {
				f := &strictFirewall{FakeIPTables: iptables.NewFakeIPTables(proto), fail: func() bool {
					calls++
					return calls >= from && calls < from+count
				}}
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
			a.enabled.Store(true)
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
				for i := range 8 {
					length, saveAgain := []int{1, 2, 4, 1000}[i/2], i%2 == 1
					reset()
					calls, from, count = 0, start, length
					err := apply(a)
					count = 0
					fatal := func(format string, args ...any) {
						t.Helper()
						t.Fatalf("commits %d+%d failed: %s\nedit error: %v", start, length, fmt.Sprintf(format, args...), err)
					}
					want, wantState := before, stateBefore
					if err == nil {
						want, wantState = edit.after, stateAfter
					}
					if got, _ := a.GroupSnapshot(); !reflect.DeepEqual(got, want) {
						fatal("unexpected groups after the edit")
					}
					if err := a.commitIPTables(); err != nil {
						fatal("the next commit fails: %v", err)
					}
					for i, g := range a.userRuleSets {
						ip := net.IPv4(203, 0, 113, byte(i+1)).To4()
						matched, err := g.addDNSAddress([]string{g.Model().Rules[0].Rule}, ip, 60)
						linked := firewalls[0].ChainExists("mangle", "RB_"+g.RuntimeKey())
						if isDirect(g.RouteInterface()) {
							linked = slices.ContainsFunc(firewalls[0].GetRules("mangle", "RB_ROUTE"), func(rule []string) bool {
								return slices.Contains(rule, "rb_"+g.RuntimeKey()+"_4")
							}) || g.restoreState.Load() != nil
						}
						if g.ConfiguredEnabled() && (!matched || err == nil && !linked) {
							fatal("a DNS answer for group %s passed without a route: matched=%t err=%v", g.IDValue(), matched, err)
						}
					}
					if !saveAgain {
						if err := a.retryRoutingRestores(time.Now().Add(time.Hour)); err != nil || len(a.RoutingStatus()) != 0 {
							fatal("recovery failed: %v, status %+v", err, a.RoutingStatus())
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
					if err := a.ReplaceGroups(edit.after); err != nil {
						fatal("the repeated edit fails: %v", err)
					}
					if status := a.RoutingStatus(); len(status) != 0 {
						fatal("the repeated edit left a status: %+v", status)
					}
					if got := state(); !reflect.DeepEqual(got, stateAfter) {
						fatal("unexpected firewall after the repeated edit:\n%s\nwant:\n%s", strings.Join(got[0], "\n"), strings.Join(stateAfter[0], "\n"))
					}
				}
			}
			check(a.ReplaceGroups(nil))
			// A new link is dropped if even its cleanup failed. Like the next
			// start, remove the sets, rules and tables that it left.
			check(nh.CleanIPSets())
			check(nh.CleanIPRules())
			for _, proto := range protocols {
				if rules, err := netlink.RuleList(familyOf(proto)); err != nil || slices.ContainsFunc(rules, func(r netlink.Rule) bool { return r.Mark >= nh.StartIdx }) {
					t.Fatalf("policy rules were left behind: %v %v", rules, err)
				}
			}
		})
	}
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
