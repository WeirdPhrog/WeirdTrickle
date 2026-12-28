package iptables

import (
	"strings"
	"testing"
)

func TestKeeneticMarkRendering(t *testing.T) {
	rule := func(s string) Rule { return ruleFromStrings(strings.Fields(s)) }
	for _, tt := range []struct {
		want, got string
		equal     bool
	}{
		{"-j MARK --set-mark 1298229097", "-j MARK --set-xmark 0x4d616769/0xffffffff", true},
		{"-j MARK --set-mark 1298229097", "-j MARK --set-xmark 0x4d616769/0xff", false},
		{"-j MARK --set-mark 1298229098", "-j MARK --set-xmark 0x4d616769/0xffffffff", false},
		{"-j CONNMARK --save-mark", "-j CONNMARK --save-mark --nfmask 0xffffffff --ctmask 0xffffffff", true},
		{"-j CONNMARK --save-mark", "-j CONNMARK --save-mark --nfmask 0xffffffff --ctmask 0xff", false},
	} {
		chain := chainOverride{rules: []Rule{rule(tt.want)}}
		commands, _, err := chain.Compile([]byte("MT_CHECK"), []Rule{rule(tt.got)})
		if err != nil || (len(commands) == 0) != tt.equal {
			t.Errorf("Compile(%+v) returned %d commands, err=%v", tt, len(commands), err)
		}
	}
}

func TestHostSourceRendering(t *testing.T) {
	rule := func(source string) Rule {
		return ruleFromStrings([]string{"-m", "conntrack", "--ctorigsrc", source, "-j", "RETURN"})
	}
	for _, tt := range []struct {
		want, got string
		equal     bool
	}{
		{"192.0.2.1", "192.0.2.1", true},
		{"192.0.2.1", "192.0.2.1/32", true},
		{"192.0.2.1", "192.0.2.1/24", false},
		{"192.0.2.1", "192.0.2.2/32", false},
		{"2001:db8::1", "2001:db8::1", true},
		{"2001:db8::1", "2001:db8::1/128", true},
		{"2001:db8::1", "2001:db8::1/32", false},
		{"2001:db8::1", "2001:db8::2", false},
	} {
		chain := chainOverride{rules: []Rule{rule(tt.want)}}
		commands, _, err := chain.Compile([]byte("MT_CHECK"), []Rule{rule(tt.got)})
		if err != nil || (len(commands) == 0) != tt.equal {
			t.Errorf("Compile(%+v) returned %d commands, err=%v", tt, len(commands), err)
		}
	}
	// Only the source may be written differently, not the rest of the rule.
	other := ruleFromStrings([]string{"-m", "conntrack", "--ctorigsrc", "192.0.2.1/32", "-j", "DROP"})
	if equivalentSource(rule("192.0.2.1"), other) {
		t.Error("a rule with another target was accepted")
	}
}
