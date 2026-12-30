//go:build testing

package magitrickle

import (
	"bytes"
	"context"
	"errors"
	"net"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"

	"github.com/vishvananda/netlink"
)

type shutdownFirewall struct {
	*iptables.FakeIPTables
	busyUntil     time.Time
	onGroupChange func()
}

func (f *shutdownFirewall) Restore(data []byte) error {
	if f.onGroupChange != nil && bytes.Contains(data, []byte("*mangle\n")) {
		f.onGroupChange()
		f.onGroupChange = nil
	}
	if time.Now().Before(f.busyUntil) {
		return iptables.FakeLockError()
	}
	return f.FakeIPTables.Restore(data)
}

func TestRoutingCleanup(t *testing.T) {
	// A 500 ms conflict clears on the third retry (100 + 200 + 400 ms).
	for _, tc := range []struct {
		name    string
		elapsed time.Duration
	}{
		{"cancel", 700 * time.Millisecond},
		{"exhausted", 700 * time.Millisecond},
		{"partialDNS", 700 * time.Millisecond},
		{"partialRouting", 0},
		{"running", 700 * time.Millisecond},
		{"persistentLock", 3 * time.Second},
		{"lockOnGroup", 3 * time.Second},
		{"lockUntilGroups", 3 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { testRoutingCleanup(t, tc.name, tc.elapsed) })
		})
	}
}

func testRoutingCleanup(t *testing.T, scenario string, wantWait time.Duration) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	vendor := [][]string{{"-j", "VENDOR"}}
	family := func(proto iptables.Protocol) (*shutdownFirewall, *iptables.IPTables) {
		f := &shutdownFirewall{FakeIPTables: iptables.NewFakeIPTables(proto)}
		table := iptables.NewIPTables(f)
		for _, name := range []string{"nat", "mangle"} {
			f.SetInitialRules(name, "PREROUTING", vendor)
			check(table.RegisterChainPatch(name, "PREROUTING"))
		}
		return f, table
	}
	v4, ip4 := family(iptables.ProtocolIPv4)
	v6, ip6 := family(iptables.ProtocolIPv6)
	nh := &netfilterTools.Helper{ChainPrefix: "MT_", IPTables4: ip4, IPTables6: ip6}
	a := &App{nfHelper: nh}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finishStartup := iptables.StartupRetries(ctx, ip4, ip6)
	if scenario == "partialRouting" {
		cancel()
		v6.busyUntil = time.Now().Add(time.Second)
		if err := nh.InitRouting(); !errors.Is(err, context.Canceled) {
			t.Fatalf("expected partial routing: %v", err)
		}
		v6.busyUntil = time.Time{}
	} else {
		check(nh.InitRouting())
		addrs := []netlink.Addr{
			{IPNet: &net.IPNet{IP: net.IPv4(192, 0, 2, 1)}},
			{IPNet: &net.IPNet{IP: net.ParseIP("2001:db8::1")}},
		}
		a.dnsOverrider = nh.PortRemap("DNSOR", 53, 3553, addrs)
		if scenario == "partialDNS" {
			// The first commit succeeds. Cancellation blocks the IPv6 commit
			// and the immediate rollback of IPv4, before any groups start.
			v6.busyUntil = time.Now().Add(500 * time.Millisecond)
			result := make(chan error, 1)
			go func() { result <- a.dnsOverrider.Enable() }()
			synctest.Wait()
			v4.busyUntil = v6.busyUntil
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("expected partial DNS: %v", err)
			}
		} else {
			check(a.dnsOverrider.Enable())
			// Exercise group removal without requiring kernel ipsets.
			for _, name := range []string{"one", "two"} {
				g := &RuleSet{setRoute: setRoute{ipsetToLink: nh.IPSetToLink(name, netfilterTools.Direct, nh.IPSet(name), false)}}
				check(g.ipsetToLink.Link(netfilterTools.Direct))
				g.enabled.Store(true)
				a.userRuleSets = append(a.userRuleSets, g)
			}
			switch scenario {
			case "exhausted":
				v4.busyUntil = time.Now().Add(30500 * time.Millisecond)
				check(ip4.RegisterChainOverride("mangle", "MT_PENDING"))
				if err := ip4.Commit(); err == nil {
					t.Fatal("expected startup budget exhaustion")
				}
			case "lockOnGroup":
				finishStartup()
				cancel()
				// The first group update blocks both families beyond the cleanup limit.
				v4.onGroupChange = func() {
					v4.busyUntil = time.Now().Add(5 * time.Second)
					v6.busyUntil = v4.busyUntil
				}
			default:
				if scenario != "cancel" {
					finishStartup()
				}
				cancel()
				v4.busyUntil = time.Now().Add(500 * time.Millisecond)
				if scenario == "persistentLock" || scenario == "lockUntilGroups" {
					v4.busyUntil = time.Now().Add(time.Minute)
				}
				if scenario == "lockUntilGroups" {
					// Too late for the first attempt to unlink DNS.
					v4.onGroupChange = func() { v4.busyUntil, v6.busyUntil = time.Time{}, time.Time{} }
				}
			}
			v6.busyUntil = v4.busyUntil
		}
		if len(v4.GetRules("nat", "MT_DNSOR")) != 2 {
			t.Fatal("DNS redirect missing before cleanup")
		}
	}
	start := time.Now()
	stops := 0
	a.cleanupRouting(func() {
		stops++
		if scenario != "persistentLock" && (v4.ChainExists("nat", "MT_DNSOR") || v6.ChainExists("nat", "MT_DNSOR")) {
			t.Error("the DNS proxy was stopped before its redirect was removed")
		}
	})
	if elapsed := time.Since(start); elapsed != wantWait || stops == 0 {
		t.Fatalf("cleanup waited %v, want %v; DNS stops: %d", elapsed, wantWait, stops)
	}
	if scenario == "persistentLock" {
		return
	}
	if scenario == "lockOnGroup" {
		for _, f := range []*shutdownFirewall{v4, v6} {
			if f.ChainExists("nat", "MT_DNSOR") || !reflect.DeepEqual(f.GetRules("nat", "PREROUTING"), vendor) {
				t.Fatalf("family %d: DNS was not unlinked before group cleanup", f.Proto())
			}
		}
		return
	}
	for _, group := range a.userRuleSets {
		if group.Enabled() {
			t.Fatal("group still enabled after cleanup")
		}
	}
	for _, f := range []*shutdownFirewall{v4, v6} {
		for _, table := range []string{"nat", "mangle"} {
			if rules := f.GetRules(table, "PREROUTING"); !reflect.DeepEqual(rules, vendor) {
				t.Fatalf("family %d %s PREROUTING after cleanup: %v", f.Proto(), table, rules)
			}
		}
		if f.ChainExists("nat", "MT_DNSOR") || f.ChainExists("mangle", "MT_ROUTE") || f.ChainExists("mangle", "MT_PENDING") {
			t.Fatalf("family %d retained owned chains", f.Proto())
		}
	}
}

// Only the cancellation itself is expected during a stop. A firewall error at
// that moment must still reach the log.
func TestRoutingErrorDuringStopIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := captureLog(t)
		ctx, cancel := context.WithCancel(t.Context())
		firewall := &shutdownFirewall{
			FakeIPTables:  iptables.NewFakeIPTables(iptables.ProtocolIPv4),
			busyUntil:     time.Now().Add(time.Hour),
			onGroupChange: cancel,
		}
		a := &App{
			nfHelper: &netfilterTools.Helper{ChainPrefix: "MT_", IPTables4: iptables.NewIPTables(firewall)},
			// Without an interface only the order of the rule sets is committed.
			subscriptions:     []*models.Subscription{{ID: intID.ID{1}, Enable: true, URL: "https://one.test", Interval: 86400}},
			subscriptionFetch: func(context.Context, string, string) (string, error) { return "new.example", nil },
			configLoadErr:     errors.New("test: skip writing configuration"),
		}
		a.enabled.Store(true)
		a.StartSubscriptionAutoUpdate(ctx)
		for _, want := range []string{"failed to sync subscriptions", "failed to rollback subscription sync"} {
			if !strings.Contains(output.String(), want) {
				t.Errorf("%q is missing in the log: %s", want, output)
			}
		}
	})
}
