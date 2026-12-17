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

func TestWildcardIndexMatchesLinearScan(t *testing.T) {
	for _, size := range []int{1, 7, 8, 10, 1000} {
		g := wildcardGroup(size)
		for _, pattern := range []string{"*foo.test", "*.Dotted.test", "*École", "a?b.*.net", "*a*b?", "**mid*", "literal", "*"} {
			g.Rules = append(g.Rules, &Rule{Type: RuleTypeWildcard, Rule: pattern, Enable: true})
			g.Rules = append(g.Rules, &Rule{Type: RuleTypeWildcard, Rule: "*disabled"})
			index := IndexDomains(g)
			for _, name := range []string{"", "zdisabled", "www.site0.example", "site0.example", "x.site7.example", "x.site999.example", "x.site1000.example", "FOO.test", "abcFoo.TEST", "dotted.test", ".dotted.test", "w.x.dotted.test", "école", "xÉCOLE", "axb.test.net", "ab.net", "aab1", "mId", "literal", "abc."} {
				want := false
				for _, rule := range g.Rules {
					if rule.Enable && rule.IsMatch(name) {
						want = true
						break
					}
				}
				if got := index.Match(name); got != want {
					t.Fatalf("%d + %q, name %q: got %t, want %t", size, pattern, name, got, want)
				}
			}
		}
	}
}

func wildcardGroup(size int) *Group {
	g := &Group{Enable: true}
	for i := 0; i < size; i++ {
		g.Rules = append(g.Rules, &Rule{Type: RuleTypeWildcard, Rule: fmt.Sprintf("*.site%d.example", i), Enable: true})
	}
	return g
}

func BenchmarkWildcardLookup(b *testing.B) {
	for _, size := range []int{1, 10, 1000} {
		index := IndexDomains(wildcardGroup(size))
		for _, query := range []struct {
			label, name string
			want        bool
		}{
			{"miss", "www.unmatched.example", false},
			{"first", "www.site0.example", true},
			{"last", fmt.Sprintf("www.site%d.example", size-1), true},
		} {
			b.Run(fmt.Sprintf("%d/%s", size, query.label), func(b *testing.B) {
				for b.Loop() {
					if index.Match(query.name) != query.want {
						b.Fatal(query.name)
					}
				}
			})
		}
	}
}

func BenchmarkMixedCaseWildcards(b *testing.B) {
	g := &Group{Enable: true}
	for i := 0; i < 100; i++ {
		g.Rules = append(g.Rules, &Rule{Type: RuleTypeWildcard, Rule: fmt.Sprintf("cdn??.Site%d.Example", i), Enable: true})
	}
	index := IndexDomains(g)
	for b.Loop() {
		if !index.Match("CDN01.SITE99.example") {
			b.Fatal("last pattern did not match")
		}
	}
}

func TestIndexPreservesWildcardCaseAndUnicode(t *testing.T) {
	unicode := IndexDomains(&Group{Enable: true, Rules: []*Rule{{Type: RuleTypeNamespace, Rule: "École", Enable: true}}})
	if unicode.Empty() || !unicode.Matches([]string{"www.école"}) {
		t.Fatal("an index with only Unicode names must not be empty")
	}
	patterns := []string{"CDN??.Example", "*.ÉCOLE", "ТЕСТ.*.РФ", "?.test", "??.рф"}
	for _, pattern := range patterns {
		rule := &Rule{Type: RuleTypeWildcard, Rule: pattern, Enable: true}
		index := IndexDomains(&Group{Enable: true, Rules: []*Rule{rule}})
		for _, name := range []string{"cdn01.EXAMPLE", "A.école", "тест.x.рФ", "K.test", "Я.РФ", "other.test"} {
			if index.Match(name) != rule.IsMatch(name) || rule.Rule != pattern {
				t.Fatalf("indexed wildcard %q changed for %q", pattern, name)
			}
		}
	}
}

func TestSuffixOnlyIndexIsNotEmpty(t *testing.T) {
	g := wildcardGroup(100)
	index := IndexDomains(g)
	if index.Empty() || !index.Matches([]string{"www.site99.example"}) || len(index.patterns) != 0 {
		t.Fatal("simple suffixes must be discoverable without a linear wildcard scan")
	}
	g.Rules = append(g.Rules, &Rule{Type: RuleTypeNamespace, Rule: "other.example", Enable: true})
	index = IndexDomains(g)
	if !index.Match("www.site99.example") || !index.Match("a.other.example") || index.Match("site99.example") {
		t.Fatal("mixing namespace and suffix rules changed wildcard semantics")
	}
}
