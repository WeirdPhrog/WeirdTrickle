package recordsCache

import (
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestBindingTargetsExpiryAndCycles(t *testing.T) {
	r := New()
	r.AddBinding("OWNER", "first", 120)
	r.AddBinding("owner", "second", 120)
	r.AddBinding("first", "owner", 120)
	r.AddAlias("alias", "owner", 120)
	r.AddAddress("first", net.IPv4(192, 0, 2, 1).To4(), 120)
	r.AddAddress("second", net.IPv4(192, 0, 2, 2).To4(), 120)
	if got := r.GetAddresses("alias"); len(got) != 2 {
		t.Fatalf("multiple targets/cycle: got %v", got)
	}
	if got := r.GetAliases("second"); !slices.Contains(got, "owner") || !slices.Contains(got, "alias") {
		t.Fatalf("missing reverse bindings: %v", got)
	}
	r.bindings["owner"]["second"] = time.Now().Add(-time.Second)
	r.reverseBindings["second"]["owner"] = r.bindings["owner"]["second"]
	r.cleanupRecords()
	r.AddAddress("second", net.IPv4(192, 0, 2, 3).To4(), 120)
	if len(r.GetAddresses("owner")) != 2 || len(r.reverseBindings["second"]) != 0 {
		t.Fatal("expired service binding survived cleanup, or took an issued address with it")
	}
}

// The client uses the address of an HTTPS target until its TTL ends, also when
// the CNAME that led to the target has changed or the HTTPS record has expired.
func TestIssuedTargetAddressOutlivesCNAMEAndBinding(t *testing.T) {
	first, later := net.IP{192, 0, 2, 1}, net.IP{192, 0, 2, 2}
	graph := map[string]func(*Records){
		"address last": func(r *Records) {
			r.AddAlias("app", "old.cdn", 60)
			r.AddBinding("old.cdn", "svc.old.cdn", 60)
			r.AddAddress("svc.old.cdn", first, 120)
		},
		"binding last": func(r *Records) {
			r.AddAddress("svc.old.cdn", first, 120)
			r.AddAlias("app", "old.cdn", 60)
			r.AddBinding("old.cdn", "svc.old.cdn", 60)
		},
		"CNAME last": func(r *Records) {
			r.AddAddress("svc.old.cdn", first, 120)
			r.AddBinding("old.cdn", "svc.old.cdn", 60)
			r.AddAlias("app", "old.cdn", 60)
		},
	}
	for name, learn := range graph {
		for change, detach := range map[string]func(*Records){
			"new CNAME":     func(r *Records) { r.AddAlias("app", "new.cdn", 120) },
			"direct answer": func(r *Records) { r.DetachAlias("app") },
			"expiry":        func(r *Records) { time.Sleep(60 * time.Second) },
		} {
			t.Run(name+", "+change, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := New()
					start := time.Now()
					learn(r)
					r.IssueTargets("app")
					detach(r)
					r.cleanupRecords()
					// The former target must not add or extend anything.
					r.AddAddress("svc.old.cdn", later, 120)
					r.AddAddress("svc.old.cdn", first, 600)
					got := r.GetAddresses("app")
					if len(got) != 1 || !got[0].Address.Equal(first) || !got[0].Deadline.Equal(start.Add(120*time.Second)) {
						t.Fatalf("addresses after the change: %v", got)
					}
					time.Sleep(time.Until(start.Add(120 * time.Second)))
					if got := r.GetAddresses("app"); len(got) != 0 {
						t.Fatalf("the address survived its TTL: %v", got)
					}
				})
			})
		}
	}
}

// A group can be rebuilt between two records of an answer. At that moment the
// shared name still leads to its former target, whose address is not for www.
func TestUnfinishedAnswerDoesNotExposeFormerTarget(t *testing.T) {
	former, current := net.IP{192, 0, 2, 1}, net.IP{192, 0, 2, 2}
	r := New()
	r.AddAlias("cdn", "old", 60)
	r.AddAddress("old", former, 60)

	r.AddAlias("www", "cdn", 60)
	if got := r.GetAddresses("www"); len(got) != 0 {
		t.Fatalf("a rebuild gave www the address %s", got[0].Address)
	}
	r.AddAlias("cdn", "new", 60)
	r.AddAddress("new", current, 60)
	if got := r.GetAddresses("www"); len(got) != 1 || !got[0].Address.Equal(current) {
		t.Fatalf("addresses after the whole answer: %v", got)
	}
}

func TestNewAnswerDoesNotShortenEarlierClientTTL(t *testing.T) {
	r := New()
	ip := net.IPv4(192, 0, 2, 1).To4()
	r.AddAddress("example", ip, 120)
	deadline := r.GetAddresses("example")[0].Deadline
	r.AddAddress("example", ip, 1)
	if got := r.GetAddresses("example")[0].Deadline; !got.Equal(deadline) {
		t.Fatal("short answer removed the lifetime of an earlier cached answer")
	}
	r.AddAlias("alias", "example", 120)
	aliasDeadline := r.aliases["alias"].Deadline
	r.AddAlias("alias", "example", 1)
	if !r.aliases["alias"].Deadline.Equal(aliasDeadline) {
		t.Fatal("short answer removed the earlier CNAME lifetime")
	}
}
