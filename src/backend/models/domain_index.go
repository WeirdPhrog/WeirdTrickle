package models

import (
	"strings"
)

// DomainIndex is immutable after construction. A namespace also covers the
// exact name, so it wins when both kinds of rule use the same key.
type DomainIndex struct {
	names    map[string]bool
	patterns []*Rule
}

func IndexDomains(group *Group) DomainIndex {
	var d DomainIndex
	if group == nil || !group.Enable {
		return d
	}
	for _, r := range group.Rules {
		if !r.Enable {
			continue
		}
		switch r.Type {
		case RuleTypeDomain, RuleTypeNamespace:
			if strings.IndexFunc(r.Rule, func(c rune) bool { return c >= 128 }) >= 0 {
				// Preserve EqualFold semantics for manually entered Unicode rules.
				d.patterns = append(d.patterns, r)
				continue
			}
			if d.names == nil {
				d.names = make(map[string]bool)
			}
			name := strings.ToLower(r.Rule)
			d.names[name] = d.names[name] || r.Type == RuleTypeNamespace
		case RuleTypeWildcard:
			d.patterns = append(d.patterns, r)
		}
	}
	return d
}

func (d DomainIndex) Empty() bool { return len(d.names) == 0 && len(d.patterns) == 0 }

func (d DomainIndex) Match(name string) bool {
	if len(d.names) > 0 {
		key := strings.ToLower(name)
		if _, ok := d.names[key]; ok {
			return true
		}
		for {
			_, suffix, found := strings.Cut(key, ".")
			if !found {
				break
			}
			if d.names[suffix] {
				return true
			}
			key = suffix
		}
	}
	for _, r := range d.patterns {
		if r.IsMatch(name) {
			return true
		}
	}
	return false
}

func (d DomainIndex) Matches(names []string) bool {
	if d.Empty() {
		return false
	}
	for _, name := range names {
		if d.Match(name) {
			return true
		}
	}
	return false
}
