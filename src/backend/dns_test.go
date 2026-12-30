package magitrickle

import (
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"
)

func TestRoutingTTLStaysFiniteWithoutOverflow(t *testing.T) {
	for _, test := range []struct {
		ttl        uint32
		additional time.Duration
		want       uint32
	}{
		{0, 0, 1},
		{0, time.Hour, 3600},
		{120, time.Hour, 3720},
		{120, 500 * time.Millisecond, 121},
		{120, -time.Second, 120},
		{maxRoutingTTL, time.Second, maxRoutingTTL},
		{^uint32(0), time.Hour, maxRoutingTTL},
		{1, time.Duration(1<<63 - 1), maxRoutingTTL},
	} {
		if got := routingTTL(test.ttl, test.additional); got != test.want {
			t.Errorf("TTL %d + %v = %d, want %d", test.ttl, test.additional, got, test.want)
		}
	}
}

// A route counts from the arrival of an answer and the client from the time when it
// gets the answer, so the client must not keep it longer than the route remains.
func TestAnswerDoesNotOutliveItsRoutes(t *testing.T) {
	for _, test := range []struct {
		ttl                 uint32
		additional, elapsed time.Duration
		want                int64 // -1 if the client must not get the answer
	}{
		{60, time.Hour, time.Millisecond, 60},
		{0, time.Hour, 10 * time.Second, 0},
		{60, 5 * time.Second, 4500 * time.Millisecond, 60},
		{60, 5 * time.Second, 4501 * time.Millisecond, 59},
		{60, 5 * time.Second, 64500 * time.Millisecond, 0},
		{60, 5 * time.Second, 64501 * time.Millisecond, -1},
		{2, 0, time.Millisecond, 1},
		{2, 0, 750 * time.Millisecond, 0},
		{2, 0, 1501 * time.Millisecond, -1},
		{1, 0, time.Millisecond, 0},
		{0, 0, time.Millisecond, 0},
		{0, 0, 501 * time.Millisecond, -1},
		// The kernel does not keep an address longer.
		{^uint32(0), time.Hour, time.Millisecond, maxRoutingTTL - 1},
	} {
		for _, data := range []string{"A 192.0.2.1", "AAAA 2001:db8::1", "CNAME target.example.", "HTTPS 1 .", "SVCB 1 ."} {
			rr, err := dns.NewRR("site.example. IN " + data)
			if err != nil {
				t.Fatal(err)
			}
			rr.Header().Ttl = test.ttl
			text, err := dns.NewRR("site.example. 3 IN TXT text")
			if err != nil {
				t.Fatal(err)
			}
			opt := &dns.OPT{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeOPT}}
			opt.SetDo()
			msg := dns.Msg{Answer: []dns.RR{rr}, Ns: []dns.RR{text}, Extra: []dns.RR{opt}}
			limited, err := limitTTLs(msg, test.additional, test.elapsed)
			if (err != nil) != (test.want < 0) {
				t.Errorf("%+v, %s: %v", test, data, err)
				continue
			}
			if msg.Answer[0] != rr || rr.Header().Ttl != test.ttl || text.Header().Ttl != 3 {
				t.Errorf("%+v, %s: the original answer has changed", test, data)
			}
			if limited == nil {
				limited = &msg
			}
			if err == nil && (int64(limited.Answer[0].Header().Ttl) != test.want || !limited.IsEdns0().Do()) {
				t.Errorf("%+v: %s", test, strings.ReplaceAll(limited.String(), "\n", " "))
			}
		}
	}
}

// Nearly every answer stays as it is, so the check must not cost memory.
func TestUnchangedAnswerIsNotCopied(t *testing.T) {
	var msg dns.Msg
	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4"} {
		rr, err := dns.NewRR("site.example. 60 IN A " + ip)
		if err != nil {
			t.Fatal(err)
		}
		msg.Answer = append(msg.Answer, rr)
	}
	msg.SetEdns0(1232, false)
	if allocations := testing.AllocsPerRun(100, func() {
		if limited, err := limitTTLs(msg, time.Hour, time.Millisecond); limited != nil || err != nil {
			t.Fatalf("%s, %v", limited, err)
		}
	}); allocations != 0 {
		t.Errorf("%v allocations", allocations)
	}
	// Only the section with a shorter TTL is copied.
	limited, err := limitTTLs(msg, 0, time.Millisecond)
	if err != nil || limited == nil || &limited.Answer[0] == &msg.Answer[0] || &limited.Extra[0] != &msg.Extra[0] {
		t.Errorf("%s, %v", limited, err)
	}
}
