//go:build integration && linux

package magitrickle

import (
	"context"
	"net"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"

	"magitrickle/constant"
)

// Removing the DNS redirect can wait for a running commit. Until then clients
// are still sent to the DNS proxy, so it has to answer.
func TestRealRuleSetSyncStopAnswersDNS(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	lo, err := netlink.LinkByName("lo")
	check(err)
	check(netlink.LinkSetUp(lo))

	packets, err := net.ListenPacket("udp4", "127.0.0.1:0")
	check(err)
	upstream := &dns.Server{PacketConn: packets, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
		_ = w.WriteMsg(new(dns.Msg).SetReply(query))
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	defer packets.Close()

	a := &App{config: constant.DefaultAppConfig, firewallRebuilt: make(chan struct{}, 1)}
	a.config.Link = []string{"lo"}
	a.config.HTTPWeb.Enabled = false
	a.config.DNSProxy.Host.Address = "127.0.0.1"
	a.config.DNSProxy.Upstream.Port = uint16(packets.LocalAddr().(*net.UDPAddr).Port)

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
	ask := func() error {
		query := new(dns.Msg).SetQuestion("example.com.", dns.TypeA)
		_, _, err := (&dns.Client{Timeout: time.Second}).Exchange(query, "127.0.0.1:3553")
		return err
	}
	redirected := func() bool {
		rules, err := exec.Command("iptables-save", "-t", "nat").Output()
		check(err)
		return strings.Contains(string(rules), "-j MT_DNSOR")
	}
	check(ask())

	a.stateMu.RLock() // As a commit does.
	cancel()
	for range 20 {
		if err := ask(); err != nil {
			a.stateMu.RUnlock()
			t.Fatal("DNS stopped before its redirect was removed:", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !redirected() {
		t.Error("the redirect was removed during a commit")
	}
	a.stateMu.RUnlock()
	check(<-stopped)
	if redirected() || ask() == nil {
		t.Error("the DNS redirect or the proxy outlived the service")
	}
}
