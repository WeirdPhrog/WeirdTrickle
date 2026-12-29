package magitrickle

import (
	"net"
	"slices"
	"sync"
	"testing"

	"magitrickle/constant"
	"magitrickle/utils/recordsCache"

	"github.com/miekg/dns"
)

func TestServiceBindingAddressesAndIPv6Filtering(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
	msg := dns.Msg{Answer: []dns.RR{}}
	for _, text := range []string{
		"www.example. 120 IN HTTPS 1 first.example. ipv4hint=192.0.2.10 ipv6hint=2001:db8::10",
		"www.example. 120 IN HTTPS 2 second.example.",
		"service.example. 120 IN SVCB 0 www.example.",
		"alias.example. 120 IN CNAME service.example.",
	} {
		rr, err := dns.NewRR(text)
		if err != nil {
			t.Fatal(err)
		}
		msg.Answer = append(msg.Answer, rr)
	}
	for _, text := range []string{"first.example. 120 IN A 192.0.2.11", "second.example. 120 IN AAAA 2001:db8::12"} {
		rr, _ := dns.NewRR(text)
		msg.Extra = append(msg.Extra, rr)
	}
	response, err := a.dnsResponseHook(nil, dns.Msg{}, msg, "udp")
	if err != nil {
		t.Fatal(err)
	}
	assertAddresses := func(want int) {
		t.Helper()
		for _, owner := range []string{"www.example", "service.example", "alias.example"} {
			if addresses := a.recordsCache.GetAddresses(owner); len(addresses) != want {
				t.Fatalf("%s: got %d addresses, want %d", owner, len(addresses), want)
			}
		}
	}
	// The client gets no IPv6 hint or AAAA, so neither is routed.
	assertAddresses(2)
	if len(response.Extra) != 1 || len(response.Answer[0].(*dns.HTTPS).Value) != 1 {
		t.Fatalf("IPv6 address/hint bypassed filtering: %s", response)
	}
	if len(msg.Answer[0].(*dns.HTTPS).Value) != 2 {
		t.Fatal("filter changed the original response")
	}
	mandatory, _ := dns.NewRR("www.example. 60 IN HTTPS 1 . mandatory=ipv6hint ipv6hint=2001:db8::10")
	if got, _ := withoutIPv6([]dns.RR{mandatory}); len(got) != 0 {
		t.Fatal("record retained after removing a mandatory parameter")
	}
	a.config.DNSProxy.DisableDropAAAA = true
	response, err = a.dnsResponseHook(nil, dns.Msg{}, msg, "udp")
	if err != nil || response != nil {
		t.Fatal("IPv6-enabled mode should preserve the original response")
	}
	assertAddresses(4)
}

func TestDNSAliasesLearnedBeforeAddresses(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
	address, _ := dns.NewRR("target.example. 60 IN A 192.0.2.1")
	alias, _ := dns.NewRR("owner.example. 60 IN CNAME target.example.")
	if err := a.handleMessage(dns.Msg{Answer: []dns.RR{address, alias}}, nil, "udp"); err != nil {
		t.Fatal(err)
	}
	addresses := a.recordsCache.GetAddresses("owner.example")
	if len(addresses) != 1 || !addresses[0].Address.Equal(net.ParseIP("192.0.2.1")) {
		t.Fatal("out-of-order CNAME chain lost its address")
	}
}

func TestHintsDoNotDetachCNAME(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
	for _, text := range []string{
		"app.example. 60 IN CNAME edge.example.",
		"app.example. 30 IN HTTPS 1 . ipv4hint=192.0.2.1",
		"app.example. 30 IN SVCB 1 . ipv6hint=2001:db8::1",
		"edge.example. 60 IN A 192.0.2.2",
	} {
		rr, err := dns.NewRR(text)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.handleMessage(dns.Msg{Answer: []dns.RR{rr}}, nil, "udp"); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.recordsCache.GetAddresses("app.example")) != 3 {
		t.Fatal("hint detached the CNAME or lost a target")
	}
}

func TestDirectAnswerDetachesFormerTargetBeforeProcessingAddresses(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
	a.recordsCache.AddAlias("app.example", "old.example", 120)
	target, _ := dns.NewRR("old.example. 60 IN A 192.0.2.3")
	direct, _ := dns.NewRR("app.example. 60 IN A 192.0.2.2")
	if err := a.handleMessage(dns.Msg{Answer: []dns.RR{target, direct}}, nil, "udp"); err != nil {
		t.Fatal(err)
	}
	got := a.recordsCache.GetAddresses("app.example")
	if len(got) != 1 || !got[0].Address.Equal(net.ParseIP("192.0.2.2")) {
		t.Fatal("former target learned before direct answer")
	}
}

// A browser asks for A, AAAA and HTTPS at once, and a site with several CDNs
// can answer each with a different CNAME. No address may lose its way back to
// the routed name, or the client would use it without a route.
func TestSimultaneousAnswersWithDifferentCNAMEsStayRouted(t *testing.T) {
	const rounds = 100
	for name, answer := range map[string]func(cdn string, ip net.IP) []dns.RR{
		"A": func(cdn string, ip net.IP) []dns.RR {
			return []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: cdn, Rrtype: dns.TypeA, Ttl: 60}, A: ip}}
		},
		"HTTPS with an additional A": func(cdn string, ip net.IP) []dns.RR {
			return []dns.RR{
				&dns.HTTPS{SVCB: dns.SVCB{Hdr: dns.RR_Header{Name: cdn, Rrtype: dns.TypeHTTPS, Ttl: 60}, Priority: 1, Target: "svc." + cdn}},
				&dns.A{Hdr: dns.RR_Header{Name: "svc." + cdn, Rrtype: dns.TypeA, Ttl: 60}, A: ip},
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
			a.publishConfigLocked()
			for i := range rounds {
				var wg sync.WaitGroup
				for n, cdn := range []string{"a.cdn-one.example.", "b.cdn-two.example."} {
					ip := net.IPv4(10, byte(n), byte(i>>8), byte(i)).To4()
					cname := &dns.CNAME{Hdr: dns.RR_Header{Name: "www.example.", Rrtype: dns.TypeCNAME, Ttl: 60}, Target: cdn}
					wg.Go(func() {
						routes, err := a.recordAnswer(append([]dns.RR{cname}, answer(cdn, ip)...))
						if err != nil || !slices.ContainsFunc(routes, func(r dnsRoute) bool {
							return r.ip.Equal(ip) && slices.Contains(r.names, "www.example")
						}) {
							t.Errorf("%s would be returned without a route: %v", ip, err)
						}
					})
				}
				wg.Wait()
			}
			// Rebuilding the set must find them as well.
			if got := len(a.recordsCache.GetAddresses("www.example")); got != 2*rounds {
				t.Fatalf("the cache knows %d of %d addresses of the routed name", got, 2*rounds)
			}
		})
	}
}
