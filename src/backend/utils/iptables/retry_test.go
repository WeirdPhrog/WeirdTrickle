//go:build testing

package iptables

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

type contendedExecutable struct {
	*FakeIPTables
	saves, restores        int
	failures, readFailures int
	failure                error
}

func (e *contendedExecutable) Save() ([]byte, error) {
	e.saves++
	if e.saves <= e.readFailures {
		return nil, e.failure
	}
	return e.FakeIPTables.Save()
}

func (e *contendedExecutable) Restore(data []byte) error {
	e.restores++
	if e.restores <= e.failures {
		// NDM changed a foreign rule during the conflicting transaction.
		e.SetInitialRules("mangle", "PREROUTING", [][]string{{"-j", "VENDOR"}})
		return e.failure
	}
	return e.FakeIPTables.Restore(data)
}

func TestCommitRetriesLockConflictFromFreshSnapshot(t *testing.T) {
	e := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4), failures: 1,
		failure: &commandFailure{"iptables-restore", errors.New("exit 4"), "Another app is currently holding the xtables lock"}}
	e.SetInitialRules("mangle", "PREROUTING", nil)
	ipt := NewIPTables(e)
	if err := ipt.RegisterChainPatch("mangle", "PREROUTING"); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Append("mangle", "PREROUTING", "-j", "MT_ROUTE"); err != nil {
		t.Fatal(err)
	}
	if err := ipt.Commit(); err != nil {
		t.Fatal(err)
	}
	if e.saves != 2 || e.restores != 2 {
		t.Fatalf("saves=%d restores=%d", e.saves, e.restores)
	}
	rules := e.GetRules("mangle", "PREROUTING")
	if len(rules) != 2 || rules[0][1] != "VENDOR" || rules[1][1] != "MT_ROUTE" {
		t.Fatalf("foreign rule lost: %v", rules)
	}
}

// rebuiltExecutable replaces the table, as the firmware does, between our save
// and restore.
type rebuiltExecutable struct {
	*FakeIPTables
	rebuilds, restores int
}

func (e *rebuiltExecutable) Restore(data []byte) error {
	e.restores++
	if e.restores <= e.rebuilds {
		e.rules["mangle"] = map[string][]Rule{}
		e.SetInitialRules("mangle", "PREROUTING", [][]string{{"-j", "VENDOR"}})
		return &commandFailure{"iptables-restore", errors.New("exit 2"),
			"iptables-restore v1.4.21: Couldn't load target `MT_1':No such file or directory"}
	}
	return e.FakeIPTables.Restore(data)
}

func TestCommitSurvivesRebuildBetweenSaveAndRestore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &rebuiltExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4)}
		e.SetInitialRules("mangle", "PREROUTING", nil)
		ipt := NewIPTables(e)
		if err := errors.Join(
			ipt.RegisterChainPatch("mangle", "PREROUTING"),
			ipt.RegisterChainOverride("mangle", "MT_1"),
			ipt.Append("mangle", "MT_1", "-j", "RETURN"),
			ipt.Append("mangle", "PREROUTING", "-j", "MT_1"),
			ipt.Commit(),
		); err != nil {
			t.Fatal(err)
		}
		// The next change relies on MT_1, which the rebuilds remove.
		e.restores, e.rebuilds = 0, conflictRetries
		if err := errors.Join(
			ipt.RegisterChainOverride("mangle", "MT_2"),
			ipt.Append("mangle", "MT_2", "-j", "MT_1"),
			ipt.Commit(),
		); err != nil {
			t.Fatal(err)
		}
		rules := e.GetRules("mangle", "PREROUTING")
		if e.restores != conflictRetries+1 || len(rules) != 2 || rules[0][1] != "VENDOR" || rules[1][1] != "MT_1" {
			t.Fatalf("restores=%d PREROUTING=%v", e.restores, rules)
		}
		if len(e.GetRules("mangle", "MT_1")) != 1 || len(e.GetRules("mangle", "MT_2")) != 1 {
			t.Fatal("own chains were not rebuilt")
		}
	})
}

func TestCommitRetriesAreBounded(t *testing.T) {
	for _, tc := range []struct {
		message string
		calls   int
		wait    time.Duration
	}{
		{"Resource temporarily unavailable", 6, 3 * time.Second},
		{"line 8 failed", conflictRetries + 1, 700 * time.Millisecond},
		{"cannot open xtables lock: Permission denied", 1, 0},
		{"unable to initialize table 'raw_out'", 1, 0},
	} {
		synctest.Test(t, func(t *testing.T) {
			e := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4), failures: 100,
				failure: &commandFailure{"iptables-restore", errors.New("exit 4"), tc.message}}
			e.SetInitialRules("mangle", "PREROUTING", nil)
			ipt := NewIPTables(e)
			if err := ipt.RegisterChainOverride("mangle", "MT_ROUTE"); err != nil {
				t.Fatal(err)
			}
			if err := ipt.Append("mangle", "MT_ROUTE", "-j", "RETURN"); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			err := ipt.Commit()
			if elapsed := time.Since(start); !errors.Is(err, e.failure) || e.restores != tc.calls || elapsed != tc.wait {
				t.Fatalf("%s: error=%v calls=%d elapsed=%v", tc.message, err, e.restores, elapsed)
			}
		})
	}
}

// Many groups are removed one by one, so a firewall that refuses every change
// must not delay the shutdown by a full round of retries for each of them.
func TestConflictRetriesShareTheCleanupBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4), failures: 1000,
			failure: &commandFailure{"iptables-restore", errors.New("exit 1"), "line 8 failed"}}
		e.SetInitialRules("mangle", "PREROUTING", nil)
		ipt := NewIPTables(e)
		if err := ipt.RegisterChainPatch("mangle", "PREROUTING"); err != nil {
			t.Fatal(err)
		}
		CleanupRetries(ipt)
		start := time.Now()
		for range 50 {
			if err := errors.Join(ipt.Append("mangle", "PREROUTING", "-j", "RETURN"), ipt.Commit()); err == nil {
				t.Fatal("failure was ignored")
			}
		}
		if elapsed := time.Since(start); elapsed != lockWait {
			t.Fatalf("cleanup waited %v", elapsed)
		}
	})
}

func TestFirstReadRetriesOnlyLockConflicts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4), readFailures: 1,
			failure: &commandFailure{"iptables-save", errors.New("exit 4"), "Another app is currently holding the xtables lock"}}
		e.SetInitialRules("mangle", "PREROUTING", [][]string{{"-j", "VENDOR"}})
		ipt := NewIPTables(e)
		rules, err := ipt.GetCurrentRules()
		if err != nil || len(rules["mangle"]["PREROUTING"]) != 1 || e.saves != 2 || e.restores != 0 {
			t.Fatalf("read failed: saves=%d restores=%d rules=%v err=%v", e.saves, e.restores, rules, err)
		}
		e.readFailures = 10
		e.failure = &commandFailure{"iptables-save", errors.New("exit 1"), "permission denied"}
		if _, err := ipt.GetCurrentRules(); err == nil || e.saves != 3 {
			t.Fatalf("permanent read failure: saves=%d err=%v", e.saves, err)
		}
	})
}

func TestStartupContentionUsesOneBudgetAndFreshRules(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		lock := FakeLockError()
		v4 := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4), failures: 6, failure: lock}
		v6 := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv6), readFailures: 100, failure: lock}
		v4.SetInitialRules("mangle", "PREROUTING", nil)
		ip4, ip6 := NewIPTables(v4), NewIPTables(v6)
		done := StartupRetries(t.Context(), ip4, nil, ip6)
		if err := ip4.RegisterChainPatch("mangle", "PREROUTING"); err != nil {
			t.Fatal(err)
		}
		if err := ip4.Append("mangle", "PREROUTING", "-j", "MT_ROUTE"); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := ip4.Commit(); err != nil {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed != 5100*time.Millisecond || v4.saves != 7 || v4.restores != 7 {
			t.Fatalf("unexpected retries: elapsed=%v saves=%d restores=%d", elapsed, v4.saves, v4.restores)
		}
		if r := v4.GetRules("mangle", "PREROUTING"); len(r) != 2 || r[0][1] != "VENDOR" || r[1][1] != "MT_ROUTE" {
			t.Fatalf("lost update: %v", r)
		}
		if _, err := ip6.GetCurrentRules(); !errors.Is(err, lock) || time.Since(start) != 30*time.Second {
			t.Fatalf("unexpected IPv6 end: elapsed=%v err=%v", time.Since(start), err)
		}
		if err := ip6.Commit(); !errors.Is(err, lock) || time.Since(start) != 30*time.Second {
			t.Fatalf("nested or reset budget: elapsed=%v err=%v", time.Since(start), err)
		}
		done()
		if err := ip6.Commit(); !errors.Is(err, lock) || time.Since(start) != 33*time.Second {
			t.Fatalf("normal runtime budget was not restored: elapsed=%v err=%v", time.Since(start), err)
		}
	})
}

func TestStartupLockWaitStopsOnCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		e := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4), readFailures: 100,
			failure: &commandFailure{"iptables-save", errors.New("exit 4"), "xtables-lock"}}
		ipt := NewIPTables(e)
		defer StartupRetries(ctx, ipt)()
		result := make(chan error, 1)
		go func() { _, err := ipt.GetCurrentRules(); result <- err }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) || e.saves != 1 {
			t.Fatalf("saves=%d err=%v", e.saves, err)
		}
		// An immediate rollback can still try once before the cleanup phase.
		e.readFailures = 0
		if _, err := ipt.GetCurrentRules(); err != nil {
			t.Fatal(err)
		}
	})
}
