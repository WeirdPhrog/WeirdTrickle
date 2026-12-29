//go:build integration && linux

package magitrickle

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

// Nothing restarts the service on Entware, so one group whose gateway does not
// answer must not leave all others without routing and the panel.
func TestRealRuleSetSyncStartsWithUnreachableGateway(t *testing.T) {
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("ip", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ip %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("link", "set", "lo", "up")
	run("link", "add", "mt-gw0", "type", "veth", "peer", "name", "mt-gw1")
	defer exec.Command("ip", "link", "del", "mt-gw0").Run()
	run("link", "set", "mt-gw0", "up")
	run("link", "set", "mt-gw1", "up")
	run("route", "add", "default", "via", "203.0.113.1", "dev", "mt-gw0", "onlink")

	group := func(id byte, iface string) *models.Group {
		return &models.Group{ID: intID.ID{id}, Interface: iface, Enable: true, Rules: []*models.Rule{
			{ID: intID.ID{id, 1}, Type: models.RuleTypeSubnet, Rule: "198.51.100.0/24", Enable: true},
		}}
	}
	a := &App{config: constant.DefaultAppConfig, firewallRebuilt: make(chan struct{}, 1)}
	a.config.Link = []string{"lo"}
	a.config.HTTPWeb.Enabled = false
	a.config.Netfilter.DisableIPv6 = true
	a.config.DNSProxy.Host.Address = "127.0.0.1"
	for _, g := range []*models.Group{group(1, "mt-gw0"), group(2, "blackhole")} {
		if err := a.AddGroup(g); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- a.Start(ctx) }()
	for !a.ready.Load() {
		select {
		case err := <-stopped:
			t.Fatal("the service did not start:", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Until the gateway is reachable, the blackhole route holds the traffic.
	table := func() string { return run("route", "show", "table", "all") }
	if routes := table(); strings.Count(routes, "blackhole default table ") != 2 {
		t.Fatalf("no blackhole route:\n%s", routes)
	}
	// An edit still reports the same problem.
	if err := a.AddGroup(group(3, "mt-gw0")); err == nil {
		t.Fatal("a new group with an unreachable gateway was accepted silently")
	}

	run("addr", "add", "203.0.113.2/24", "dev", "mt-gw0")
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(table(), "default via 203.0.113.1 dev mt-gw0 table "); {
		if time.Now().After(deadline) {
			t.Fatalf("the route was not added after the gateway became reachable:\n%s", table())
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}
