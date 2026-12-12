package config

import (
	"testing"
	"time"

	"go.yaml.in/yaml/v2"
)

func TestDurationUnits(t *testing.T) {
	for _, tc := range []struct {
		input        string
		timeout, ttl time.Duration
	}{
		{"dnsProxy: {timeout: 500us}\nnetfilter: {ipset: {additionalTTL: 500ms}}", 500 * time.Microsecond, 500 * time.Millisecond},
		{"dnsProxy: {timeout: 5000}\nnetfilter: {ipset: {additionalTTL: 3600}}", 5 * time.Second, time.Hour},
		{"dnsProxy: {timeout: 1.5s}\nnetfilter: {ipset: {additionalTTL: 0}}", 1500 * time.Millisecond, 0},
	} {
		var a App
		if err := yaml.Unmarshal([]byte(tc.input), &a); err != nil {
			t.Fatal(err)
		}
		if got, err := ParseDuration(*a.DNSProxy.Timeout, "ms"); err != nil || got != tc.timeout {
			t.Fatalf("timeout: %s %v", got, err)
		}
		if got, err := ParseDuration(*a.Netfilter.IPSet.AdditionalTTL, "s"); err != nil || got != tc.ttl {
			t.Fatalf("TTL: %s %v", got, err)
		}
	}
}
