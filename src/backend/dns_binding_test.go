package magitrickle

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"reflect"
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

// As soon as an answer tells that a name does not lead to its former target any more,
// the next address of the target must not get into the groups of the name. That also
// applies to answers that leave nothing to route. The client still uses the address
// that it has got.
func TestAnswerReplacesFormerLink(t *testing.T) {
	const former, truncated = true, true
	type testCase struct {
		question, answer, extra string
		rcode                   int
		truncated               bool
		former                  bool // the name still leads to its former target
	}
	tests := []testCase{
		{question: "A", answer: "www.example. 60 IN A 192.0.2.3"},
		{question: "A", answer: "www.example. 60 IN A 0.0.0.0"},
		{question: "A", answer: "www.example. 60 IN A 127.0.0.1"},
		{question: "A", answer: "www.example. 60 IN CNAME new.example."},
		// By default the client does not get these.
		{question: "AAAA", answer: "www.example. 60 IN AAAA ::"},
		{question: "AAAA", answer: "www.example. 60 IN AAAA ::1"},
		{question: "AAAA", answer: "www.example. 60 IN AAAA 2001:db8::1"},
		{question: "AAAA", answer: "cdn.example. 60 IN AAAA 2001:db8::1", former: former},
		// Hints can coexist with a CNAME.
		{question: "HTTPS", answer: "www.example. 60 IN HTTPS 1 . ipv4hint=0.0.0.0 ipv6hint=::1", former: former},

		{question: "A", rcode: dns.RcodeNameError},
		{question: "AAAA", rcode: dns.RcodeNameError},
		{question: "HTTPS", rcode: dns.RcodeNameError},
		{question: "A", rcode: dns.RcodeNameError, answer: "WWW.example. 60 IN CNAME gone.example."},
		// Here the target does not exist, but the name still leads to it.
		{question: "A", rcode: dns.RcodeNameError, answer: "WWW.example. 60 IN CNAME cdn.example.", former: former},
		{question: "A", rcode: dns.RcodeNameError, truncated: truncated, former: former},

		{question: "A", rcode: dns.RcodeSuccess},
		{question: "A", rcode: dns.RcodeSuccess, truncated: truncated, former: former},
		// Filters often leave these without an answer, although there is a CNAME.
		{question: "AAAA", rcode: dns.RcodeSuccess, former: former},
		{question: "HTTPS", rcode: dns.RcodeSuccess, former: former},
		{question: "A", rcode: dns.RcodeServerFailure, former: former},
		{question: "A", rcode: dns.RcodeRefused, former: former},
	}
	// Whatever a failed or truncated answer contains, it does not replace the link.
	for _, failed := range []testCase{{rcode: dns.RcodeServerFailure}, {rcode: dns.RcodeRefused}, {truncated: truncated}, {rcode: dns.RcodeNameError, truncated: truncated}} {
		failed.former = former
		for _, record := range []string{"A 192.0.2.3", "A 0.0.0.0", "AAAA ::", "AAAA 2001:db8::1", "CNAME new.example."} {
			failed.question, _, _ = strings.Cut(record, " ")
			failed.answer, failed.extra = "www.example. 60 IN "+record, ""
			tests = append(tests, failed)
			failed.answer, failed.extra = "", failed.answer
			tests = append(tests, failed)
		}
	}
	for _, test := range tests {
		for _, link := range []string{"www.example. 60 IN CNAME cdn.example.", "www.example. 60 IN HTTPS 1 cdn.example."} {
			if strings.Contains(link, "HTTPS") && (test.rcode != dns.RcodeNameError || test.answer != "") {
				continue // Only NXDOMAIN for the name itself tells that there is no such record.
			}
			for _, disableDropAAAA := range []bool{false, true} {
				a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
				a.config.DNSProxy.DisableDropAAAA = disableDropAAAA
				respond := func(question string, rcode int, truncated bool, extra string, records ...string) {
					t.Helper()
					query := new(dns.Msg).SetQuestion("www.example.", dns.StringToType[question])
					reply := new(dns.Msg).SetRcode(query, rcode)
					reply.Truncated = truncated
					reply.Answer = parseRecords(t, records...)
					reply.Extra = parseRecords(t, extra)
					response, err := a.dnsResponseHook(nil, *query, *reply, "udp")
					if err != nil || response != nil && response.Rcode != rcode {
						t.Fatalf("response %v, error %v", response, err)
					}
				}
				respond("A", dns.RcodeSuccess, false, "", link, "cdn.example. 60 IN A 192.0.2.1")
				respond(test.question, test.rcode, test.truncated, test.extra, test.answer)
				respond("A", dns.RcodeSuccess, false, "", "cdn.example. 60 IN A 192.0.2.2")
				known := func(ip net.IP) bool {
					return slices.ContainsFunc(a.recordsCache.GetAddresses("www.example"), func(address *recordsCache.Address) bool {
						return address.Address.Equal(ip)
					})
				}
				if !known(net.IPv4(192, 0, 2, 1)) || known(net.IPv4(192, 0, 2, 2)) != test.former {
					t.Errorf("%s, then %s: %s %q %q, truncated %v, IPv6 %v: issued address %v, next address of the former target %v", link,
						test.question, dns.RcodeToString[test.rcode], test.answer, test.extra, test.truncated, disableDropAAAA,
						known(net.IPv4(192, 0, 2, 1)), known(net.IPv4(192, 0, 2, 2)))
				}
			}
		}
	}
}

func parseRecords(t *testing.T, texts ...string) (records []dns.RR) {
	t.Helper()
	for _, text := range texts {
		rr, err := dns.NewRR(text)
		if err != nil {
			t.Fatal(err)
		}
		if rr != nil {
			records = append(records, rr)
		}
	}
	return records
}

// Some clients do not ask again over TCP. A truncated answer is therefore routed like
// a full one, together with what is known from other answers, but the names keep the
// links that they had before.
func TestTruncatedAnswerIsRoutedWithoutItsLinks(t *testing.T) {
	type answer struct {
		truncated bool
		records   []string
	}
	const former, address = "www.example. 60 IN CNAME former.example.", "cdn.example. 300 IN A 192.0.2.1"
	for _, link := range []string{"www.example. 60 IN CNAME CDN.example.", "www.example. 60 IN HTTPS 1 CDN.example.", "www.example. 60 IN SVCB 1 CDN.example."} {
		for name, test := range map[string]struct {
			answers []answer
			linked  bool // the next address of the target also belongs to the name
		}{
			"address, link":                     {[]answer{{false, []string{address}}, {false, []string{link}}}, true},
			"address, truncated link":           {[]answer{{false, []string{address}}, {true, []string{link}}}, false},
			"truncated address, link":           {[]answer{{true, []string{address}}, {false, []string{link}}}, true},
			"truncated address, truncated link": {[]answer{{true, []string{address}}, {true, []string{link}}}, false},
			"link, truncated address":           {[]answer{{false, []string{link}}, {true, []string{address}}}, true},
			"truncated link and address":        {[]answer{{true, []string{address, link}}}, false},
			"link, the same truncated with another TTL": {[]answer{{false, []string{link}},
				{true, []string{address, strings.Replace(link, " 60 ", " 600 ", 1)}}}, true},
			"address, truncated chain": {[]answer{{false, []string{address}}, {true, []string{
				strings.Replace(link, "CDN", "middle", 1), "middle.example. 60 IN CNAME cdn.example."}}}, false},
			"known alias, address, truncated link": {[]answer{{false, []string{"alias.example. 60 IN CNAME www.example."}},
				{false, []string{address}}, {true, []string{link}}}, false},
		} {
			for _, first := range []answer{{}, {records: []string{former}}} {
				a := &App{config: constant.DefaultAppConfig, recordsCache: recordsCache.New()}
				var routes []dnsRoute
				for _, answer := range append([]answer{first}, test.answers...) {
					record, before := a.recordAnswer, a.recordsCache.Links("www.example")
					if answer.truncated {
						record = a.recordTruncated
					}
					var err error
					if routes, err = record(parseRecords(t, answer.records...), time.Hour); err != nil {
						t.Fatal(err)
					}
					if answer.truncated && !reflect.DeepEqual(before, a.recordsCache.Links("www.example")) {
						t.Errorf("%s, %s: the truncated answer changed the links", link, name)
					}
				}
				until := a.recordsCache.GetAddresses("cdn.example")[0].Deadline
				owners := []string{"www.example"}
				if strings.HasPrefix(name, "known alias") {
					owners = append(owners, "alias.example")
				}
				for _, owner := range owners {
					if !slices.ContainsFunc(routes, func(route dnsRoute) bool {
						return slices.Contains(route.names, owner) && route.ip.Equal(net.IPv4(192, 0, 2, 1)) && route.until.Equal(until)
					}) {
						t.Errorf("%s, %s: no route for %s in %v", link, name, owner, routes)
					}
					if known := a.recordsCache.GetAddresses(owner); len(known) != 1 || !known[0].Address.Equal(net.IPv4(192, 0, 2, 1)) || !known[0].Deadline.Equal(until) {
						t.Errorf("%s, %s: %s loses the address when its group is rebuilt: %v", link, name, owner, known)
					}
				}
				if linked := slices.Contains(a.recordsCache.GetAliases("cdn.example"), "www.example"); linked != test.linked {
					t.Errorf("%s, %s: the next address of the target belongs to the name: %v", link, name, linked)
				}
			}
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
