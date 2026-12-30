package magitrickle

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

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

// An upstream blocklist gives the same address to names of many groups, which would
// have to wait for each other after a failure.
func TestBlockedAnswersAreNotRouted(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
	var records []dns.RR
	for _, text := range []string{
		"ads.example. 60 IN A 0.0.0.0", "ads.example. 60 IN A 127.0.0.1", "ads.example. 60 IN A 192.0.2.1",
		"ads.example. 60 IN AAAA ::", "ads.example. 60 IN AAAA ::1", "ads.example. 60 IN HTTPS 1 . ipv4hint=0.0.0.0 ipv6hint=::",
	} {
		rr, err := dns.NewRR(text)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, rr)
	}
	routes, err := a.recordAnswer(records, time.Hour)
	if known := a.recordsCache.GetAddresses("ads.example"); err != nil || len(known) != 1 || len(routes) == 0 ||
		slices.ContainsFunc(routes, func(r dnsRoute) bool { return !r.ip.Equal(net.IPv4(192, 0, 2, 1)) }) {
		t.Fatalf("%v, routes %v, known addresses %v", err, routes, known)
	}
}

// Even if it is not routed, such an answer replaces a CNAME like any other. The next
// address of the former target must not get into the groups of the blocked name.
func TestBlockedAnswerReplacesCNAME(t *testing.T) {
	record := func(a *App, text string) []string {
		t.Helper()
		rr, err := dns.NewRR(text)
		if err != nil {
			t.Fatal(err)
		}
		routes, err := a.recordAnswer([]dns.RR{rr}, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, route := range routes {
			names = append(names, route.names...)
		}
		return names
	}
	for answer, linked := range map[string]bool{
		"A 0.0.0.0": false, "A 127.0.0.1": false, "AAAA ::": false, "AAAA ::1": false, "AAAA ::ffff:0.0.0.0": false,
		"HTTPS 1 . ipv4hint=0.0.0.0 ipv6hint=::1": true, // Hints can coexist with a CNAME.
	} {
		a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
		record(a, "www.example. 60 IN CNAME cdn.example.")
		record(a, "www.example. 60 IN "+answer)
		if names := record(a, "cdn.example. 60 IN A 192.0.2.1"); slices.Contains(names, "www.example") != linked {
			t.Errorf("%s: the address of the CDN belongs to %v", answer, names)
		}
	}
}

func TestDNSAliasesLearnedBeforeAddresses(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
	address, _ := dns.NewRR("target.example. 60 IN A 192.0.2.1")
	alias, _ := dns.NewRR("owner.example. 60 IN CNAME target.example.")
	if _, err := a.handleMessage(dns.Msg{Answer: []dns.RR{address, alias}}, nil, "udp"); err != nil {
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
		if _, err := a.handleMessage(dns.Msg{Answer: []dns.RR{rr}}, nil, "udp"); err != nil {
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
	if _, err := a.handleMessage(dns.Msg{Answer: []dns.RR{target, direct}}, nil, "udp"); err != nil {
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
						routes, err := a.recordAnswer(append([]dns.RR{cname}, answer(cdn, ip)...), 0)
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

// The rebuilt set of a new name must not get what the shared target resolved to
// for others. In a "direct" group such an address would bypass the VPN.
func TestNewCNAMEDoesNotInheritFormerAddresses(t *testing.T) {
	for name, former := range map[string][]string{
		"expired HTTPS": {"cdn.example. 1 IN HTTPS 1 old.example.", "old.example. 60 IN A 192.0.2.1"},
		"expired SVCB":  {"cdn.example. 1 IN SVCB 1 old.example.", "old.example. 60 IN A 192.0.2.1"},
		"expired CNAME": {"cdn.example. 1 IN CNAME old.example.", "old.example. 60 IN A 192.0.2.1"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
				a.config.Netfilter.IPSet.AdditionalTTL = 0
				a.publishConfigLocked()
				answer := func(records ...string) {
					t.Helper()
					var msg dns.Msg
					for _, text := range records {
						rr, err := dns.NewRR(text)
						if err != nil {
							t.Fatal(err)
						}
						msg.Answer = append(msg.Answer, rr)
					}
					if _, err := a.handleMessage(msg, nil, "udp"); err != nil {
						t.Fatal(err)
					}
				}
				answer(former...)
				time.Sleep(2 * time.Second)
				answer("www.example. 60 IN CNAME cdn.example.", "cdn.example. 60 IN A 192.0.2.2")
				for owner, want := range map[string]int{"www.example": 1, "cdn.example": 2} {
					if got := a.recordsCache.GetAddresses(owner); len(got) != want {
						t.Errorf("%s has %d addresses, want %d", owner, len(got), want)
					}
				}
			})
		})
	}
}

// Rebuilding a group must give exactly the addresses that the answers gave it:
// a lost one leaves a client without a route, a foreign one takes another route
// than it should. Random answers are compared with a plain model that goes
// through all links again after every answer.
func TestRebuildMatchesRoutedAddresses(t *testing.T) {
	names := []string{"www.example", "app.example", "one.example", "two.example", "svc.example"}
	type lifetimes map[string]time.Time
	extend := func(all map[string]lifetimes, name, key string, deadline time.Time) {
		if all[name] == nil {
			all[name] = make(lifetimes)
		}
		if deadline.After(all[name][key]) {
			all[name][key] = deadline
		}
	}
	live := func(entries lifetimes) string {
		var list []string
		for key, deadline := range entries {
			if time.Now().Before(deadline) {
				list = append(list, fmt.Sprintf("%s until %s", key, deadline.Format("05.000")))
			}
		}
		slices.Sort(list)
		return strings.Join(list, ", ")
	}
	for seed := range uint64(300) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 0))
			a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
			a.config.Netfilter.IPSet.AdditionalTTL = 0
			a.publishConfigLocked()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a.recordsCache.StartCleanup(ctx, 7*time.Second)
			addresses, bindings, aliases := map[string]lifetimes{}, map[string]lifetimes{}, map[string]lifetimes{}
			given, routed := map[string]lifetimes{}, map[string]lifetimes{}
			var log []string
			for range 25 {
				time.Sleep(time.Duration(random.IntN(6)) * time.Second)
				now := time.Now()
				var answer []dns.RR
				add := func(format string, args ...any) time.Time {
					ttl := 1 + random.IntN(20)
					text := fmt.Sprintf(format, append([]any{ttl}, args...)...)
					rr, err := dns.NewRR(text)
					if err != nil {
						t.Fatal(err)
					}
					log = append(log, now.Format("05 ")+rr.String())
					answer = append(answer, rr)
					return now.Add(time.Duration(ttl) * time.Second)
				}
				address := func(name string) {
					ip := fmt.Sprintf("192.0.2.%d", random.IntN(8))
					extend(addresses, name, ip, add("%[2]s. %[1]d IN A %[3]s", name, ip))
					delete(aliases, name)
				}
				// A chain of up to two CNAMEs, then addresses, a service or nothing.
				chain := random.Perm(len(names))
				name := names[chain[0]]
				for _, i := range chain[1 : 1+random.IntN(3)] {
					deadline := add("%[2]s. %[1]d IN CNAME %[3]s.", name, names[i])
					if !now.Before(aliases[name][names[i]]) {
						delete(aliases, name)
					}
					extend(aliases, name, names[i], deadline)
					name = names[i]
				}
				switch target := names[chain[3]]; random.IntN(5) {
				case 0, 1:
					address(name)
				case 2:
					extend(bindings, name, target, add("%[2]s. %[1]d IN HTTPS 1 %[3]s.", name, target))
					if random.IntN(3) != 0 {
						address(target)
					}
				case 3:
					ip := fmt.Sprintf("192.0.2.%d", random.IntN(8))
					extend(addresses, name, ip, add("%[2]s. %[1]d IN HTTPS 1 . ipv4hint=%[3]s", name, ip))
				}
				random.Shuffle(len(answer), func(i, j int) { answer[i], answer[j] = answer[j], answer[i] })
				routes, err := a.recordAnswer(answer, 0)
				if err != nil {
					t.Fatal(err)
				}
				for _, route := range routes {
					for _, name := range route.names {
						extend(routed, name, route.ip.String(), route.until)
					}
				}
				for _, owner := range names {
					for queue, seen := []string{owner}, map[string]bool{owner: true}; len(queue) > 0; queue = queue[1:] {
						for ip, deadline := range addresses[queue[0]] {
							if now.Before(deadline) {
								extend(given, owner, ip, deadline)
							}
						}
						for _, links := range []map[string]lifetimes{aliases, bindings} {
							for target, deadline := range links[queue[0]] {
								if now.Before(deadline) && !seen[target] {
									seen[target] = true
									queue = append(queue, target)
								}
							}
						}
					}
				}
				for _, name := range names {
					rebuilt := lifetimes{}
					if slices.Contains(a.recordsCache.ListKnownDomains(), name) {
						for _, address := range a.recordsCache.GetAddresses(name) {
							rebuilt[address.Address.String()] = address.Deadline
						}
					}
					if want := live(given[name]); live(rebuilt) != want || live(routed[name]) != want {
						t.Fatalf("seed %d, %s\n  rebuilt: %s\n  routed:  %s\n  want:    %s\nanswers:\n%s",
							seed, name, live(rebuilt), live(routed[name]), want, strings.Join(log, "\n"))
					}
				}
			}
		})
	}
}
