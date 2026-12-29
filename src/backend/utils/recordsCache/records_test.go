package recordsCache

import (
	"bytes"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestLoop(t *testing.T) {
	r := New()
	r.AddAlias("1", "2", 60)
	r.AddAlias("2", "1", 60)
	if r.GetAddresses("1") != nil {
		t.Fatal("loop detected")
	}
	if r.GetAddresses("2") != nil {
		t.Fatal("loop detected")
	}
}

func TestCName(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 60)
	r.AddAlias("gateway.example.com", "example.com", 60)
	_, records := r.IssueTargets("gateway.example.com")
	if records == nil {
		t.Fatal("no records")
	}
	if !bytes.Equal(records[0].Address, []byte{1, 2, 3, 4}) {
		t.Fatal("cname mismatch")
	}
}

func TestA(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 60)
	records := r.GetAddresses("example.com")
	if records == nil {
		t.Fatal("no records")
	}
	if !bytes.Equal(records[0].Address, []byte{1, 2, 3, 4}) {
		t.Fatal("cname mismatch")
	}
}

func TestDeprecated(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 0)
	time.Sleep(time.Second)
	records := r.GetAddresses("example.com")
	if records != nil {
		t.Fatal("deprecated records")
	}
}

func TestNotExistedA(t *testing.T) {
	r := New()
	records := r.GetAddresses("example.com")
	if records != nil {
		t.Fatal("not existed records")
	}
}

func TestNotExistedCNameAlias(t *testing.T) {
	r := New()
	r.AddAlias("gateway.example.com", "example.com", 60)
	records := r.GetAddresses("gateway.example.com")
	if records != nil {
		t.Fatal("not existed records")
	}
}

func TestReplacing(t *testing.T) {
	r := New()
	r.AddAlias("gateway.example.com", "example.com", 60)
	r.AddAddress("gateway.example.com", []byte{1, 2, 3, 4}, 60)
	records := r.GetAddresses("gateway.example.com")
	if !bytes.Equal(records[0].Address, []byte{1, 2, 3, 4}) {
		t.Fatal("mismatch")
	}
}

func TestAliases(t *testing.T) {
	r := New()
	r.AddAddress("1", []byte{1, 2, 3, 4}, 60)
	r.AddAlias("2", "1", 60)
	r.AddAlias("3", "2", 60)
	r.AddAlias("4", "2", 60)
	r.AddAlias("5", "1", 60)
	aliases := r.GetAliases("1")
	if aliases == nil {
		t.Fatal("no aliases")
	}
	if !slices.Contains(aliases, "1") {
		t.Fatal("no 1")
	}
	if !slices.Contains(aliases, "2") {
		t.Fatal("no 2")
	}
	if !slices.Contains(aliases, "3") {
		t.Fatal("no 3")
	}
	if !slices.Contains(aliases, "4") {
		t.Fatal("no 4")
	}
	if !slices.Contains(aliases, "5") {
		t.Fatal("no 5")
	}
}

func TestMultipleAddresses(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 60)
	r.AddAddress("example.com", []byte{5, 6, 7, 8}, 60)
	r.AddAddress("example.com", []byte{9, 10, 11, 12}, 60)

	records := r.GetAddresses("example.com")
	if len(records) != 3 {
		t.Fatalf("expected 3 addresses, got %d", len(records))
	}
}

func TestAddressDeadlineUpdate(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 1)
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 60) // same IP, longer TTL

	records := r.GetAddresses("example.com")
	if len(records) != 1 {
		t.Fatalf("expected 1 address, got %d", len(records))
	}

	time.Sleep(time.Second * 2)
	records = r.GetAddresses("example.com")
	if records == nil {
		t.Fatal("address should still be valid after TTL update")
	}
}

// A rule set rebuilds its ipsets from this cache, and the two forms go to
// different sets, so neither may replace the other.
func TestIPv4AndMappedAddressesStaySeparate(t *testing.T) {
	v4 := net.IPv4(192, 0, 2, 1).To4()
	mapped := net.IPv4(192, 0, 2, 1).To16()
	if !v4.Equal(mapped) {
		t.Fatal("net.IP.Equal must treat both forms as one address for this test to mean anything")
	}

	r := New()
	r.AddAddress("example.com", v4, 60)
	r.AddAddress("example.com", mapped, 60)

	records := r.GetAddresses("example.com")
	if len(records) != 2 {
		t.Fatalf("expected both forms, got %d", len(records))
	}
	if len(records[0].Address) != net.IPv4len || len(records[1].Address) != net.IPv6len {
		t.Fatalf("address forms changed: %v, %v", records[0].Address, records[1].Address)
	}
}

func TestLiveAddressDoesNotHideCNAME(t *testing.T) {
	r := New()
	r.AddAddress("app", net.IPv4(192, 0, 2, 1).To4(), 3600)
	r.AddAlias("app", "edge", 3600)
	r.AddAlias("edge", "cdn", 3600)
	r.AddAddress("cdn", net.ParseIP("2001:db8::1"), 3600)
	if got := r.GetAddresses("app"); len(got) != 2 || len(got[1].Address) != net.IPv6len {
		t.Fatalf("missing address after CNAME change: %v", got)
	}
}

func TestAliasUpdate(t *testing.T) {
	r := New()
	r.AddAddress("target1", []byte{1, 1, 1, 1}, 60)
	r.AddAddress("target2", []byte{2, 2, 2, 2}, 60)

	r.AddAlias("alias", "target1", 60)
	r.IssueTargets("alias")
	records := r.GetAddresses("alias")
	if !bytes.Equal(records[0].Address, []byte{1, 1, 1, 1}) {
		t.Fatal("should resolve to target1")
	}

	// Update alias to point to target2
	r.AddAlias("alias", "target2", 60)
	r.IssueTargets("alias")
	records = r.GetAddresses("alias")
	if len(records) != 2 || !bytes.Equal(records[1].Address, []byte{2, 2, 2, 2}) || !bytes.Equal(records[0].Address, []byte{1, 1, 1, 1}) {
		t.Fatal("expected current and previously issued IPs")
	}
	r.AddAddress("target1", []byte{3, 3, 3, 3}, 90)
	if len(r.GetAddresses("alias")) != 2 {
		t.Fatal("still following old target")
	}
	if !records[0].Deadline.Equal(r.addresses["target1"][0].Deadline) {
		t.Fatal("retained IP lifetime changed")
	}
	r.issued["alias"][0].Deadline = time.Now().Add(-time.Second)
	if got := r.GetAddresses("alias"); len(got) != 1 || got[0].Address[0] != 2 {
		t.Fatal("expired address retained")
	}

	// Verify reverse index updated correctly
	aliases1 := r.GetAliases("target1")
	if slices.Contains(aliases1, "alias") {
		t.Fatal("alias should not point to target1 anymore")
	}

	aliases2 := r.GetAliases("target2")
	if !slices.Contains(aliases2, "alias") {
		t.Fatal("alias should point to target2")
	}
}

func TestAliasesWithExpiredAddress(t *testing.T) {
	r := New()
	r.AddAddress("1", []byte{1, 2, 3, 4}, 0)
	r.AddAlias("2", "1", 60)

	time.Sleep(time.Second)
	r.cleanupRecords()

	aliases := r.GetAliases("1")
	if aliases == nil {
		t.Fatal("no aliases")
	}
	records := r.GetAddresses("2")
	if records != nil {
		t.Fatal("no addresses should be here")
	}
}

func TestExpiredAliasInChain(t *testing.T) {
	r := New()
	r.AddAddress("target", []byte{1, 2, 3, 4}, 60)
	r.AddAlias("middle", "target", 0) // expires immediately
	r.AddAlias("start", "middle", 60)

	time.Sleep(time.Second)

	records := r.GetAddresses("start")
	if records != nil {
		t.Fatal("should not resolve through expired alias")
	}
}

func TestDeepCNameChain(t *testing.T) {
	r := New()
	r.AddAddress("level5", []byte{5, 5, 5, 5}, 60)
	r.AddAlias("level4", "level5", 60)
	r.AddAlias("level3", "level4", 60)
	r.AddAlias("level2", "level3", 60)
	r.AddAlias("level1", "level2", 60)

	_, records := r.IssueTargets("level1")
	if records == nil {
		t.Fatal("should resolve deep chain")
	}
	if !bytes.Equal(records[0].Address, []byte{5, 5, 5, 5}) {
		t.Fatal("wrong address from deep chain")
	}
}

func TestListKnownDomains(t *testing.T) {
	r := New()
	r.AddAddress("domain1.com", []byte{1, 1, 1, 1}, 60)
	r.AddAddress("domain2.com", []byte{2, 2, 2, 2}, 60)
	r.AddAlias("alias1.com", "domain1.com", 60)
	r.AddAlias("alias2.com", "domain2.com", 60)
	r.IssueTargets("alias1.com")
	r.IssueTargets("alias2.com")

	domains := r.ListKnownDomains()
	if len(domains) != 4 {
		t.Fatalf("expected 4 domains, got %d", len(domains))
	}

	expected := []string{"domain1.com", "domain2.com", "alias1.com", "alias2.com"}
	for _, e := range expected {
		if !slices.Contains(domains, e) {
			t.Fatalf("missing domain: %s", e)
		}
	}
}

func TestSelfAlias(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 2, 3, 4}, 60)
	r.AddAlias("example.com", "example.com", 60) // self-reference should be ignored

	records := r.GetAddresses("example.com")
	if records == nil {
		t.Fatal("self-alias should not break resolution")
	}
	if !bytes.Equal(records[0].Address, []byte{1, 2, 3, 4}) {
		t.Fatal("wrong address")
	}
}

func TestPartialExpiredAddresses(t *testing.T) {
	r := New()
	r.AddAddress("example.com", []byte{1, 1, 1, 1}, 0)  // expires immediately
	r.AddAddress("example.com", []byte{2, 2, 2, 2}, 60) // valid

	time.Sleep(time.Second)

	records := r.GetAddresses("example.com")
	if len(records) != 1 {
		t.Fatalf("expected 1 valid address, got %d", len(records))
	}
	if !bytes.Equal(records[0].Address, []byte{2, 2, 2, 2}) {
		t.Fatal("wrong address returned")
	}
}

func TestCleanup(t *testing.T) {
	r := New()
	r.AddAddress("expired.com", []byte{1, 1, 1, 1}, 0)
	r.AddAddress("valid.com", []byte{2, 2, 2, 2}, 60)
	r.AddAlias("expired-alias.com", "valid.com", 0)
	r.AddAlias("valid-alias.com", "valid.com", 60)
	r.AddAlias("valid-expired-alias.com", "expired.com", 60)

	time.Sleep(time.Second)
	r.cleanupRecords()

	domains := r.ListKnownDomains()
	if slices.Contains(domains, "expired.com") {
		t.Fatal("expired address should be cleaned up")
	}
	if r.aliases["expired-alias.com"] != nil {
		t.Fatal("expired alias should be cleaned up")
	}
	if !slices.Contains(domains, "valid.com") {
		t.Fatal("valid address should remain")
	}
	if r.aliases["valid-alias.com"] == nil || r.aliases["valid-expired-alias.com"] == nil {
		t.Fatal("valid alias should remain")
	}
}

func TestGetAliasesNoReverse(t *testing.T) {
	r := New()
	r.AddAddress("standalone.com", []byte{1, 2, 3, 4}, 60)

	aliases := r.GetAliases("standalone.com")
	if len(aliases) != 1 {
		t.Fatalf("expected 1 alias (itself), got %d", len(aliases))
	}
	if aliases[0] != "standalone.com" {
		t.Fatal("should contain itself")
	}
}

func TestGetAliasesUnknownDomain(t *testing.T) {
	r := New()
	aliases := r.GetAliases("unknown.com")
	if len(aliases) != 1 || aliases[0] != "unknown.com" {
		t.Fatal("unknown domain should return only itself")
	}
}

func TestDirectAnswerStopsLearningOldCNAMETarget(t *testing.T) {
	r := New()
	r.AddAlias("app.example", "old.cdn.example", 3601)
	first := net.IP{192, 0, 2, 1}
	r.AddAddress("old.cdn.example", first, 7200)
	r.AddAddress("app.example", net.IP{192, 0, 2, 2}, 3660)
	r.AddAddress("old.cdn.example", net.IP{192, 0, 2, 3}, 3660)
	got := r.GetAddresses("app.example")
	if slices.Contains(r.GetAliases("old.cdn.example"), "app.example") {
		t.Error("new answers for former CNAME target are still routed for owner")
	}
	if len(got) != 2 || !slices.ContainsFunc(got, func(a *Address) bool { return a.Address.Equal(first) }) {
		t.Errorf("expected only the two addresses already issued for app.example, got %v", got)
	}
}

func TestIssuedAddressOutlivesShorterCNAME(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New()
		first := net.IP{192, 0, 2, 1}
		r.AddAlias("app.example", "old.cdn.example", 3610)
		r.AddAddress("old.cdn.example", first, 10800)
		received := r.GetAddresses("app.example")
		if len(received) != 1 || !received[0].Address.Equal(first) {
			t.Fatal("expected initial A record")
		}

		time.Sleep(3611 * time.Second)
		r.cleanupRecords()
		r.AddAlias("app.example", "new.cdn.example", 3660)
		r.AddAddress("new.cdn.example", net.IP{192, 0, 2, 2}, 3660)
		r.AddAddress("old.cdn.example", net.IP{192, 0, 2, 3}, 3660)
		got := r.GetAddresses("app.example")
		if len(got) != 2 || !slices.ContainsFunc(got, func(a *Address) bool {
			return a.Address.Equal(first) && a.Deadline.Equal(received[0].Deadline)
		}) {
			t.Fatalf("rebuilding an unchanged domain lost the live A record: %v", got)
		}
	})
}

func TestExpiredCNAMEStopsLearningBeforeCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New()
		r.AddAddress("target", net.IP{192, 0, 2, 1}, 90)
		r.AddAlias("app", "middle", 1)
		r.AddAlias("middle", "target", 10)
		r.IssueTargets("app")
		r.IssueTargets("middle")
		time.Sleep(time.Second)
		r.AddAddress("target", net.IP{192, 0, 2, 2}, 120)
		if len(r.GetAddresses("app")) != 1 || len(r.GetAddresses("middle")) != 2 {
			t.Fatal("expired owner followed new target data, or lost its old address")
		}
		time.Sleep(89 * time.Second)
		if len(r.GetAddresses("app")) != 0 {
			t.Fatal("old address survived its TTL")
		}
	})
}

func TestNamesOfAddress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New()
		ip := net.IP{192, 0, 2, 1}
		r.AddAddress("Short", ip, 60)
		r.AddAlias("www", "long", 60)
		r.AddAddress("long", ip, 120)
		r.AddAddress("other", net.IP{192, 0, 2, 2}, 120)
		r.AddAddress("mapped", ip.To16(), 120)
		expect := func(want ...string) {
			t.Helper()
			got := r.GetNames(ip)
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		}
		// The client may use the address of www as long as that of its target.
		expect("long", "short", "www")
		time.Sleep(time.Minute)
		expect("long", "www")
		time.Sleep(time.Minute)
		expect()
	})
}
