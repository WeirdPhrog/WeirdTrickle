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
