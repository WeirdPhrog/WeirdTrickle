//go:build integration && linux

package magitrickle

import (
	"fmt"
	"net/netip"
	"testing"
	"time"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"

	"github.com/miekg/dns"
	"github.com/vishvananda/netlink"
)

func TestRealRuleSetSyncDNSBindings(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nh, err := netfilterTools.New("DN_", "dn_", false, false, 30000)
	check(err)
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		for table, chain := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD", "nat": "POSTROUTING"} {
			check(ipt.RegisterChainPatch(table, chain))
		}
	}
	check(nh.InitRouting())
	defer nh.CleanIPTables()
	a := &App{config: constant.DefaultAppConfig, nfHelper: nh, recordsCache: recordsCache.New()}
	a.config.Netfilter.IPSet.AdditionalTTL = 0
	a.enabled.Store(true)
	check(a.AddGroup(&models.Group{ID: intID.ID{31}, Interface: "blackhole", Enable: true, Rules: []*models.Rule{{ID: intID.ID{32}, Type: models.RuleTypeDomain, Rule: "www.example", Enable: true}}}))
	g := a.userRuleSets[0]
	defer g.Disable()
	query := new(dns.Msg)
	query.SetQuestion("www.example.", dns.TypeHTTPS)
	reply := new(dns.Msg)
	reply.SetReply(query)
	binding, err := dns.NewRR("www.example. 120 IN HTTPS 1 target.example. ipv4hint=192.0.2.10 ipv6hint=2001:db8::10")
	check(err)
	reply.Answer = []dns.RR{binding}
	extra, err := dns.NewRR("target.example. 120 IN A 192.0.2.11")
	check(err)
	reply.Extra = []dns.RR{extra}
	response, err := a.dnsResponseHook(nil, *query, *reply, "udp")
	check(err)
	if response.Rcode != dns.RcodeSuccess {
		t.Fatal("HTTPS response failed")
	}
	// AAAA filtering is on by default: the client gets no IPv6 hint, so it is not routed.
	subnets, err := g.ListSubnets()
	check(err)
	if v4, v6 := countFamilies(subnets); v4 != 2 || v6 != 0 {
		t.Fatalf("dropped IPv6 hint reached the kernel: %v", subnets)
	}
	a.config.DNSProxy.DisableDropAAAA = true
	_, err = a.dnsResponseHook(nil, *query, *reply, "udp")
	check(err)
	assertSets := func() {
		t.Helper()
		subnets, err := g.ListSubnets()
		check(err)
		if v4, v6 := countFamilies(subnets); v4 != 2 || v6 != 1 {
			t.Fatalf("hints/additional addresses missing from kernel: %v", subnets)
		}
		for prefix, until := range subnets {
			if prefix.Addr().Is4() && time.Until(until) < 100*time.Second {
				t.Fatalf("short DNS answer reduced existing timeout: %v", until)
			}
		}
	}
	assertSets()
	binding.Header().Ttl = 1
	_, err = a.dnsResponseHook(nil, *query, *reply, "udp")
	check(err)
	assertSets()
	check(g.Sync())
	assertSets()
	// Keep an issued address across CNAME expiry and a real set replacement.
	answer := func(text string) {
		t.Helper()
		rr, err := dns.NewRR(text)
		check(err)
		_, err = a.handleMessage(dns.Msg{Answer: []dns.RR{rr}}, nil, "udp")
		check(err)
	}
	answer("www.example. 1 IN CNAME short.example.")
	answer("short.example. 120 IN A 192.0.2.20")
	time.Sleep(time.Second)
	answer("www.example. 120 IN CNAME cdn.example.")
	answer("cdn.example. 120 IN A 192.0.2.21")
	answer("www.example. 120 IN A 192.0.2.22")
	answer("cdn.example. 120 IN A 192.0.2.23")
	// A client without TCP uses a truncated answer, but it is no reason to learn a link.
	cut := *reply
	cut.Truncated, cut.Answer, cut.Extra = true, parseRecords(t, "www.example. 120 IN CNAME cut.example.", "cut.example. 120 IN A 192.0.2.24"), nil
	response, err = a.dnsResponseHook(nil, *query, cut, "udp")
	check(err)
	if response != nil && (response.Rcode != dns.RcodeSuccess || !response.Truncated || len(response.Answer) != len(cut.Answer)) {
		t.Fatalf("the client did not get the truncated answer: %v", response)
	}
	answer("cut.example. 120 IN A 192.0.2.25")
	// Its other half may come in a full answer. Only a link that comes first in a
	// truncated answer is not remembered for the address.
	half := func(truncated bool, text string) {
		t.Helper()
		reply := dns.Msg{MsgHdr: dns.MsgHdr{Response: true, Truncated: truncated}, Question: query.Question, Answer: parseRecords(t, text)}
		_, err := a.dnsResponseHook(nil, *query, reply, "udp")
		check(err)
	}
	for i, link := range []string{"CNAME", "HTTPS 1", "SVCB 1"} {
		for n, truncated := range []struct{ address, link bool }{{false, true}, {true, false}, {true, true}} {
			target := fmt.Sprintf("half%d-%d.example.", i, n)
			half(truncated.address, fmt.Sprintf("%s 120 IN A 192.0.2.%d", target, 30+3*i+n))
			half(truncated.link, "www.example. 1 IN "+link+" "+target)
		}
		for n, truncated := range []bool{false, true} {
			target := fmt.Sprintf("later%d-%d.example.", i, n)
			half(true, "www.example. 120 IN "+link+" "+target)
			half(truncated, fmt.Sprintf("%s 120 IN A 192.0.2.%d", target, 40+2*i+n))
		}
	}
	assertIssued := func() {
		t.Helper()
		current, err := g.ListSubnets()
		check(err)
		for _, host := range []string{"192.0.2.20/32", "192.0.2.21/32", "192.0.2.22/32", "192.0.2.24/32",
			"192.0.2.30/32", "192.0.2.31/32", "192.0.2.32/32", "192.0.2.33/32", "192.0.2.34/32", "192.0.2.35/32", "192.0.2.36/32", "192.0.2.37/32", "192.0.2.38/32"} {
			if current[netip.MustParsePrefix(host)].IsZero() {
				t.Fatalf("missing issued address %s in %v", host, current)
			}
		}
		for _, host := range []string{"192.0.2.23/32", "192.0.2.25/32",
			"192.0.2.40/32", "192.0.2.41/32", "192.0.2.42/32", "192.0.2.43/32", "192.0.2.44/32", "192.0.2.45/32"} {
			if _, ok := current[netip.MustParsePrefix(host)]; ok {
				t.Fatalf("unexpected address %s, to which the name does not lead, in %v", host, current)
			}
		}
	}
	assertIssued()
	check(g.Sync())
	assertIssued()

	// Simulate a kernel/ipset failure, then ensure the client never receives
	// a successful DNS answer containing an address we failed to route.
	check(nh.CleanIPTables())
	check(netlink.IpsetDestroy("dn_" + g.RuntimeKey() + "_4"))
	failed, err := dns.NewRR("www.example. 120 IN A 192.0.2.99")
	check(err)
	reply.Answer, reply.Extra = []dns.RR{failed}, nil
	response, err = a.dnsResponseHook(nil, *query, *reply, "udp")
	check(err)
	if response == nil || response.Rcode != dns.RcodeServerFailure || len(response.Answer) != 0 {
		t.Fatalf("unroutable address was returned to the client: %v", response)
	}
}

// Two answers with different CNAMEs give the client two addresses. A change of
// the group's rules rebuilds the set and must keep both.
func TestRealRuleSetSyncKeepsAddressesOfFormerCNAME(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	nh, err := netfilterTools.New("DK_", "dk_", false, true, 32000)
	check(err)
	for table, chain := range map[string]string{"mangle": "PREROUTING", "filter": "FORWARD", "nat": "POSTROUTING"} {
		check(nh.IPTables4.RegisterChainPatch(table, chain))
	}
	check(nh.InitRouting())
	defer nh.CleanIPTables()
	for i, tc := range []struct{ name, answer, extra string }{
		{"A", "%s. 120 IN A %s", ""},
		{"HTTPS hint", "%s. 120 IN HTTPS 1 . ipv4hint=%s", ""},
		{"HTTPS target", "%[1]s. 120 IN HTTPS 1 svc.%[1]s.", "svc.%s. 120 IN A %s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &App{config: constant.DefaultAppConfig, nfHelper: nh, recordsCache: recordsCache.New()}
			a.enabled.Store(true)
			id := byte(33 + i)
			group := func(domains ...string) *models.Group {
				g := &models.Group{ID: intID.ID{id}, Interface: "blackhole", Enable: true}
				for n, domain := range domains {
					g.Rules = append(g.Rules, &models.Rule{ID: intID.ID{id, byte(n + 1)}, Type: models.RuleTypeDomain, Rule: domain, Enable: true})
				}
				return g
			}
			check(a.AddGroup(group("www.example")))
			g := a.userRuleSets[0]
			defer g.Disable()
			record := func(format string, args ...any) dns.RR {
				t.Helper()
				rr, err := dns.NewRR(fmt.Sprintf(format, args...))
				check(err)
				return rr
			}
			for cdn, ip := range map[string]string{"one.example": "192.0.2.1", "two.example": "192.0.2.2"} {
				msg := dns.Msg{Answer: []dns.RR{record("www.example. 120 IN CNAME %s.", cdn)}}
				if tc.extra == "" {
					msg.Answer = append(msg.Answer, record(tc.answer, cdn, ip))
				} else {
					msg.Answer = append(msg.Answer, record(tc.answer, cdn))
					msg.Extra = []dns.RR{record(tc.extra, cdn, ip)}
				}
				_, err := a.handleMessage(msg, nil, "udp")
				check(err)
			}
			assertBoth := func(when string) {
				t.Helper()
				subnets, err := g.ListSubnets()
				check(err)
				for _, host := range []string{"192.0.2.1/32", "192.0.2.2/32"} {
					if subnets[netip.MustParsePrefix(host)].IsZero() {
						t.Fatalf("%s: no route for %s in %v", when, host, subnets)
					}
				}
			}
			assertBoth("after the answers")
			check(a.UpdateGroup(group("www.example", "other.example")))
			assertBoth("after a rule change")
		})
	}
}
