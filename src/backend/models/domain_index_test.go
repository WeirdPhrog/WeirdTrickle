package models

import (
	"fmt"
	"testing"
)

func TestDomainIndexAgreesWithRules(t *testing.T) {
	g := &Group{Enable: true, Rules: []*Rule{
		{Type: RuleTypeDomain, Rule: "example.COM", Enable: true},
		{Type: RuleTypeNamespace, Rule: "suB.example.com", Enable: true},
		{Type: RuleTypeDomain, Rule: "sub.example.com", Enable: true},
		{Type: RuleTypeWildcard, Rule: "*.wild.?om", Enable: true},
		{Type: RuleTypeDomain, Rule: "É.test", Enable: true},
		{Type: RuleTypeNamespace, Rule: "disabled"},
	}}
	d := IndexDomains(g)
	for _, name := range []string{"Example.com", "sub.example.COM", "a.sUb.example.com", "a.notsub.example.com", "badexample.com", "é.TEST", "other.example.com", "test.wild.com", "x.disabled", "example.com."} {
		want := false
		for _, r := range g.Rules {
			want = want || (r.Enable && r.IsMatch(name))
		}
		if d.Match(name) != want {
			t.Errorf("%s, want %v", name, want)
		}
	}
}

func BenchmarkDomainLookup(b *testing.B) {
	g := &Group{Enable: true}
	for i := 0; i < 100000; i++ {
		g.Rules = append(g.Rules, &Rule{Type: RuleTypeNamespace, Rule: fmt.Sprintf("d%d.example", i), Enable: true})
	}
	d := IndexDomains(g)
	const name = "www.d99999.example"
	b.Run("scan", func(b *testing.B) {
		for b.Loop() {
			for _, r := range g.Rules {
				if r.IsMatch(name) {
					break
				}
			}
		}
	})
	b.Run("index", func(b *testing.B) {
		for b.Loop() {
			if !d.Match(name) {
				b.Fatal("miss")
			}
		}
	})
}
