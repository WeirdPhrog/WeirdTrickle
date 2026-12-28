//go:build testing

package magitrickle

import (
	"errors"
	"testing"

	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"
)

type brokenFirewall struct {
	*iptables.FakeIPTables
	broken bool
}

func (f *brokenFirewall) Restore(data []byte) error {
	if f.broken {
		return errors.New("restore failed")
	}
	return f.FakeIPTables.Restore(data)
}

// The netfilter.d hook must restore each family even if the other one fails,
// and request one policy routing check however many hooks a rebuild fires.
func TestFirewallHookRestoresFamiliesIndependently(t *testing.T) {
	v4 := &brokenFirewall{FakeIPTables: iptables.NewFakeIPTables(iptables.ProtocolIPv4)}
	v6 := &brokenFirewall{FakeIPTables: iptables.NewFakeIPTables(iptables.ProtocolIPv6)}
	nh := &netfilterTools.Helper{ChainPrefix: "MT_", IPTables4: iptables.NewIPTables(v4), IPTables6: iptables.NewIPTables(v6)}
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		if err := ipt.RegisterChainPatch("mangle", "PREROUTING"); err != nil {
			t.Fatal(err)
		}
	}
	if err := nh.InitRouting(); err != nil {
		t.Fatal(err)
	}
	a := &App{nfHelper: nh, firewallRebuilt: make(chan struct{}, 1)}
	for _, broken := range []*brokenFirewall{v4, v6} {
		working := v6
		if broken == v6 {
			working = v4
		}
		for _, f := range []*brokenFirewall{v4, v6} {
			f.SetInitialRules("mangle", "PREROUTING", nil)
		}
		broken.broken = true
		for range 3 {
			if err := a.ForceCommitIPTables(); err == nil {
				t.Fatal("failure was not reported")
			}
		}
		broken.broken = false
		if len(working.GetRules("mangle", "PREROUTING")) != 1 {
			t.Fatalf("family %d was not restored after a failure in the other one", working.Proto())
		}
	}
	if len(a.firewallRebuilt) != 1 {
		t.Fatalf("queued %d routing checks, want 1", len(a.firewallRebuilt))
	}
}

// Network checks do not read iptables. If a hook fails, they must finish its
// work, and also enable an egress guard that failed at startup.
func TestNetworkChecksFinishFailedFirewallWork(t *testing.T) {
	fake := &brokenFirewall{FakeIPTables: iptables.NewFakeIPTables(iptables.ProtocolIPv4)}
	nh := &netfilterTools.Helper{ChainPrefix: "MT_", IpsetPrefix: "mt_", IPTables4: iptables.NewIPTables(fake)}
	if err := nh.IPTables4.RegisterChainPatch("mangle", "PREROUTING"); err != nil {
		t.Fatal(err)
	}
	if err := nh.InitRouting(); err != nil {
		t.Fatal(err)
	}
	a := &App{nfHelper: nh, firewallRebuilt: make(chan struct{}, 1)}
	expect := func(marks, guards int) {
		t.Helper()
		if got := len(fake.GetRules("mangle", "PREROUTING")); got != marks {
			t.Fatalf("%d routing rules, want %d", got, marks)
		}
		if got := len(fake.GetRules("raw_out", "POSTROUTING")); got != guards {
			t.Fatalf("%d guard rules, want %d", got, guards)
		}
	}
	rebuild := func() { fake.SetInitialRules("mangle", "PREROUTING", nil) }

	rebuild()
	fake.broken = true
	if a.ForceCommitIPTables() == nil {
		t.Fatal("failure was not reported")
	}
	// The event loop retries sooner after an error.
	failing := func() {
		t.Helper()
		for range 2 {
			if a.resyncNetworkState() == nil {
				t.Fatal("failure was not reported")
			}
		}
	}
	working := func() {
		t.Helper()
		fake.broken = false
		if err := a.resyncNetworkState(); err != nil {
			t.Fatal(err)
		}
	}
	failing()
	expect(0, 0)
	working()
	expect(1, 0)

	// Without a failure there is nothing to repeat.
	rebuild()
	working()
	expect(0, 0)

	nh.FakeEgressGuard("raw_out")
	fake.broken = true
	failing()
	expect(0, 0)
	working()
	expect(1, 1) // A commit includes every table.
}
