//go:build testing

package iptables

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// splitRules parses one rule per line, as they follow the chain in iptables-save.
func splitRules(lines ...string) [][]string {
	rules := [][]string{}
	for _, line := range lines {
		rules = append(rules, strings.Fields(line))
	}
	return rules
}

// The chain may have rules of the firmware or of an earlier run. A commit applies
// what is registered for it, and only if something is different.
func TestCommitChain(t *testing.T) {
	const table, chain = "filter", "TEST"
	patch, override, remove := (*IPTables).RegisterChainPatch, (*IPTables).RegisterChainOverride, (*IPTables).RegisterChainDelete
	add := func(rule string) func(*IPTables) error {
		return func(ipt *IPTables) error { return ipt.Append(table, chain, strings.Fields(rule)...) }
	}
	insert := func(rule string) func(*IPTables) error {
		return func(ipt *IPTables) error { return ipt.Insert(table, chain, 1, strings.Fields(rule)...) }
	}
	del := func(rule string) func(*IPTables) error {
		return func(ipt *IPTables) error { return ipt.Delete(table, chain, strings.Fields(rule)...) }
	}
	type edits = []func(*IPTables) error
	for _, tc := range []struct {
		name     string
		before   [][]string // nil if there is no such chain
		register func(ipt *IPTables, table, chain string) error
		edits    edits
		want     [][]string
		restores int
	}{
		{"patch: append", splitRules("-i eth0 -j ACCEPT", "-j DROP"), patch, edits{add("-i eth2 -j ACCEPT")}, splitRules("-i eth0 -j ACCEPT", "-j DROP", "-i eth2 -j ACCEPT"), 1},
		{"patch: insert", splitRules("-d 10.0.0.0/8 -j ACCEPT"), patch, edits{insert("-j DROP")}, splitRules("-j DROP", "-d 10.0.0.0/8 -j ACCEPT"), 1},
		{"patch: delete", splitRules("-p tcp -j ACCEPT", "-p udp -j ACCEPT", "-j DROP"), patch, edits{del("-p udp -j ACCEPT")}, splitRules("-p tcp -j ACCEPT", "-j DROP"), 1},
		{"patch: existing rule", splitRules("-j ACCEPT"), patch, edits{add("-j ACCEPT")}, splitRules("-j ACCEPT"), 0},
		{"patch: duplicates", splitRules("-j ACCEPT", "-j ACCEPT", "-j DROP"), patch, edits{add("-j ACCEPT")}, splitRules("-j ACCEPT", "-j DROP"), 1},
		{"patch: last edit wins", splitRules("-j ACCEPT"), patch, edits{del("-j ACCEPT"), add("-j ACCEPT"), add("-j DROP"), del("-j DROP")}, splitRules("-j ACCEPT"), 0},
		{"override", splitRules("-j OLD_CHAIN", "-j DROP"), override, edits{add("-j MARK --set-mark 1"), add("-j CONNMARK --save-mark")}, splitRules("-j MARK --set-mark 1", "-j CONNMARK --save-mark"), 1},
		{"override: same rules", splitRules("-j ACCEPT"), override, edits{add("-j ACCEPT")}, splitRules("-j ACCEPT"), 0},
		{"override: fewer rules", splitRules("-j ACCEPT", "-j DROP"), override, edits{add("-j ACCEPT")}, splitRules("-j ACCEPT"), 1},
		{"override: second of three rules", splitRules("-j ACCEPT", "-j OLD_CHAIN", "-j DROP"), override, edits{add("-j ACCEPT"), add("-j NEW_CHAIN"), add("-j DROP")}, splitRules("-j ACCEPT", "-j NEW_CHAIN", "-j DROP"), 1},
		{"override: last of three rules", splitRules("-j ACCEPT", "-j MY_CHAIN", "-j DROP"), override, edits{add("-j ACCEPT"), add("-j MY_CHAIN"), add("-j REJECT")}, splitRules("-j ACCEPT", "-j MY_CHAIN", "-j REJECT"), 1},
		{"override: new chain", nil, override, edits{add("-j ACCEPT")}, splitRules("-j ACCEPT"), 1},
		{"override: new empty chain", nil, override, nil, splitRules(), 1},
		{"delete", splitRules("-j ACCEPT", "-j DROP"), remove, nil, nil, 1},
		{"delete: empty chain", splitRules(), remove, nil, nil, 1},
		{"delete: no chain", nil, remove, nil, nil, 0},
		{"delete: later edits", splitRules("-j ACCEPT"), remove, edits{add("-j DROP"), insert("-j LOG"), del("-j ACCEPT")}, nil, 1},
	} {
		for _, proto := range []Protocol{ProtocolIPv4, ProtocolIPv6} {
			t.Run(fmt.Sprintf("%s/family=%d", tc.name, proto), func(t *testing.T) {
				fake := &contendedExecutable{FakeIPTables: NewFakeIPTables(proto)}
				if tc.before != nil {
					fake.SetInitialRules(table, chain, tc.before)
				}
				ipt := NewIPTables(fake)
				if err := tc.register(ipt, table, chain); err != nil {
					t.Fatal(err)
				}
				for _, edit := range tc.edits {
					if err := edit(ipt); err != nil {
						t.Fatal(err)
					}
				}
				for range 2 { // The second commit has nothing to do.
					if err := ipt.Commit(); err != nil {
						t.Fatal(err)
					}
				}
				if got := fake.GetRules(table, chain); !reflect.DeepEqual(got, tc.want) || fake.ChainExists(table, chain) != (tc.want != nil) {
					t.Errorf("got %v, want %v", got, tc.want)
				}
				if fake.restores != tc.restores || ipt.Proto() != proto {
					t.Errorf("%d restores for family %d, want %d for %d", fake.restores, ipt.Proto(), tc.restores, proto)
				}
			})
		}
	}
}

// Chains of one table share a restore, and an edit goes on from the last commit.
func TestCommitSeveralChains(t *testing.T) {
	fake := &contendedExecutable{FakeIPTables: NewFakeIPTables(ProtocolIPv4)}
	fake.SetInitialRules("filter", "INPUT", splitRules("-j ACCEPT"))
	fake.SetInitialRules("filter", "FORWARD", splitRules("-j OLD_RULE"))
	fake.SetInitialRules("filter", "TO_DELETE", splitRules("-j SOMETHING"))
	ipt := NewIPTables(fake)
	check := func(restores int, input, forward [][]string) {
		t.Helper()
		if err := ipt.Commit(); err != nil {
			t.Fatal(err)
		}
		if got := fake.GetRules("filter", "INPUT"); !reflect.DeepEqual(got, input) {
			t.Errorf("INPUT: got %v, want %v", got, input)
		}
		if got := fake.GetRules("filter", "FORWARD"); !reflect.DeepEqual(got, forward) {
			t.Errorf("FORWARD: got %v, want %v", got, forward)
		}
		if fake.ChainExists("filter", "TO_DELETE") || fake.restores != restores {
			t.Errorf("chain deleted: %t, %d restores, want %d", !fake.ChainExists("filter", "TO_DELETE"), fake.restores, restores)
		}
	}
	if err := errors.Join(
		ipt.RegisterChainPatch("filter", "INPUT"),
		ipt.Append("filter", "INPUT", "-j", "DROP"),
		ipt.RegisterChainOverride("filter", "FORWARD"),
		ipt.Append("filter", "FORWARD", "-j", "NEW_RULE"),
		ipt.RegisterChainDelete("filter", "TO_DELETE"),
	); err != nil {
		t.Fatal(err)
	}
	check(1, splitRules("-j ACCEPT", "-j DROP"), splitRules("-j NEW_RULE"))
	if err := ipt.Append("filter", "FORWARD", "-j", "DROP"); err != nil {
		t.Fatal(err)
	}
	check(2, splitRules("-j ACCEPT", "-j DROP"), splitRules("-j NEW_RULE", "-j DROP"))
}

func TestEditOfUnregisteredChainFails(t *testing.T) {
	ipt := NewIPTables(NewFakeIPTables(ProtocolIPv4))
	for name, err := range map[string]error{
		"append": ipt.Append("filter", "NONEXISTENT", "-j", "ACCEPT"),
		"insert": ipt.Insert("filter", "NONEXISTENT", 1, "-j", "ACCEPT"),
		"delete": ipt.Delete("filter", "NONEXISTENT", "-j", "ACCEPT"),
	} {
		if !errors.Is(err, ErrChainNotInitialized) {
			t.Errorf("%s: got %v, want %v", name, err, ErrChainNotInitialized)
		}
	}
}

func TestDNSJumpKeepsPriorityAfterFirmwareChanges(t *testing.T) {
	for _, protocol := range []Protocol{ProtocolIPv4, ProtocolIPv6} {
		fw := &contendedExecutable{FakeIPTables: NewFakeIPTables(protocol)}
		ipt := NewIPTables(fw)
		if err := ipt.RegisterChainPatch("nat", "PREROUTING"); err != nil {
			t.Fatal(err)
		}
		jump := []string{"-j", "MT_DNSOR"}
		if err := ipt.Insert("nat", "PREROUTING", 1, jump...); err != nil {
			t.Fatal(err)
		}
		udp := []string{"-p", "udp", "--dport", "53", "-j", "REDIRECT", "--to-ports", "41100"}
		tcp := []string{"-p", "tcp", "--dport", "53", "-j", "REDIRECT", "--to-ports", "41100"}
		want := [][]string{jump, udp, tcp}
		for _, rules := range [][][]string{{udp, jump, tcp}, {jump, udp, tcp, jump}, {udp, tcp}} {
			fw.SetInitialRules("nat", "PREROUTING", rules)
			before := fw.restores
			for range 2 {
				if err := ipt.Commit(); err != nil {
					t.Fatal(err)
				}
				if got := fw.GetRules("nat", "PREROUTING"); !reflect.DeepEqual(got, want) {
					t.Fatalf("initial %v, got %v, want %v", rules, got, want)
				}
			}
			if fw.restores != before+1 {
				t.Fatal("repair must use a single restore and leave subsequent commits unchanged")
			}
		}
	}
}

type probeExecutable struct {
	*FakeIPTables
	failing string
	known   []string
}

func (e *probeExecutable) Tables() ([]string, error) { return e.known, nil }

func (e *probeExecutable) Restore(data []byte) error {
	if bytes.Contains(data, []byte("*"+e.failing+"\n")) {
		return FakeTableError(e.failing)
	}
	return e.FakeIPTables.Restore(data)
}

// The kernel may initialize tables on demand, so a table that is not listed yet
// says nothing about a failure in another one.
func TestProbeBlamesOnlyTheFailedTable(t *testing.T) {
	for _, tc := range []struct {
		failing     string
		unavailable bool
	}{{"nat", true}, {"filter", false}} {
		ipt := NewIPTables(&probeExecutable{NewFakeIPTables(ProtocolIPv6), tc.failing, []string{"filter", "mangle"}})
		err := ipt.Probe("filter", "mangle", "nat")
		if err == nil || errors.Is(err, ErrUnavailable) != tc.unavailable {
			t.Errorf("%s: %v", tc.failing, err)
		}
		if err := ipt.Probe("mangle"); err != nil {
			t.Errorf("working table: %v", err)
		}
	}
}
