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
		if equivalentMark(rule(tt.want), rule(tt.got)) != tt.equal {
			t.Errorf("unexpected comparison for %+v", tt)
		}
	}
}
