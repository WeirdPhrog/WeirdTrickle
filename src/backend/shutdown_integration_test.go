//go:build integration && linux

package magitrickle

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

// Removing the DNS redirect can wait for a busy firewall. Until then clients are
// still sent to the DNS proxy, so it has to answer, also for routed domains.
func TestRealRuleSetSyncStopAnswersDNS(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	// iptables-restore waits as long as the file exists.
	dir := t.TempDir()
	busy := filepath.Join(dir, "busy")
	restore, err := exec.LookPath("iptables-restore")
	check(err)
	script := fmt.Sprintf("#!/bin/sh\nwhile [ -e '%s' ]; do sleep 0.02; done\nexec %s \"$@\"\n", busy, restore)
	check(os.WriteFile(filepath.Join(dir, "iptables-restore"), []byte(script), 0o755))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))

	lo, err := netlink.LinkByName("lo")
	check(err)
	check(netlink.LinkSetUp(lo))

	packets, err := net.ListenPacket("udp4", "127.0.0.1:0")
	check(err)
	upstream := &dns.Server{PacketConn: packets, Handler: dns.HandlerFunc(func(w dns.ResponseWriter, query *dns.Msg) {
		reply := new(dns.Msg).SetReply(query)
		reply.Answer = []dns.RR{&dns.A{
			Hdr: dns.RR_Header{Name: query.Question[0].Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60},
			A:   net.IPv4(198, 51, 100, 7),
		}}
		_ = w.WriteMsg(reply)
	})}
	go func() { _ = upstream.ActivateAndServe() }()
	defer packets.Close()

	a := &App{config: constant.DefaultAppConfig, firewallRebuilt: make(chan struct{}, 1)}
	a.config.Link = []string{"lo"}
	a.config.HTTPWeb.Enabled = false
	a.config.Netfilter.DisableIPv6 = true
	a.config.DNSProxy.Host.Address = "127.0.0.1"
	a.config.DNSProxy.Upstream.Port = uint16(packets.LocalAddr().(*net.UDPAddr).Port)
	check(a.AddGroup(&models.Group{ID: intID.ID{1}, Interface: "blackhole", Enable: true, Rules: []*models.Rule{
		{ID: intID.ID{2}, Type: models.RuleTypeDomain, Rule: "routed.example", Enable: true},
	}}))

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
		for _, name := range []string{"other.example.", "routed.example."} {
			query := new(dns.Msg).SetQuestion(name, dns.TypeA)
			reply, _, err := (&dns.Client{Timeout: time.Second}).Exchange(query, "127.0.0.1:3553")
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			if len(reply.Answer) != 1 {
				return fmt.Errorf("%s: no address: %v", name, reply)
			}
		}
		return nil
	}
	redirected := func() bool {
		rules, err := exec.Command("iptables-save", "-t", "nat").Output()
		check(err)
		return strings.Contains(string(rules), "-j MT_DNSOR")
	}
	check(ask())

	check(os.WriteFile(busy, nil, 0o600))
	a.stateMu.RLock() // A commit requested by a hook may still be running.
	cancel()
	for range 20 {
		if err := ask(); err != nil {
			t.Error("DNS stopped before its redirect was removed:", err)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	a.stateMu.RUnlock()
	if !redirected() {
		t.Error("the redirect was removed while the firewall was busy")
	}
	check(os.Remove(busy))
	check(<-stopped)
	if redirected() || ask() == nil {
		t.Error("the DNS redirect or the proxy outlived the service")
	}
}
