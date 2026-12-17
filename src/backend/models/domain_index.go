package models

import "strings"

// DomainIndex is immutable after construction. A namespace also covers the
// exact name, so it wins when both kinds of rule use the same key.
type DomainIndex struct {
	names         map[string]bool
	patterns      []string
	unicodeNames  []*Rule
	suffixes      map[string]bool
	suffixLengths []int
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
				d.unicodeNames = append(d.unicodeNames, r)
				continue
			}
			if d.names == nil {
				d.names = make(map[string]bool)
			}
			name := strings.ToLower(r.Rule)
			d.names[name] = d.names[name] || r.Type == RuleTypeNamespace
		case RuleTypeWildcard:
			// Normalize once per rule, then once per lookup, including Unicode.
			d.patterns = append(d.patterns, strings.ToLower(r.Rule))
		}
	}
	// A short scan is cheaper for a handful of patterns. Only a single
	// leading star is equivalent to a literal suffix, including an empty one.
	const threshold = 8
	if len(d.patterns) >= threshold {
		d.indexSuffixes()
	}
	return d
}

func (d *DomainIndex) indexSuffixes() {
	lengths := make(map[int]bool)
	rest := d.patterns[:0]
	for _, pattern := range d.patterns {
		suffix, ok := strings.CutPrefix(pattern, "*")
		if !ok || strings.ContainsAny(suffix, "*?") {
			rest = append(rest, pattern)
			continue
		}
		if d.suffixes == nil {
			d.suffixes = make(map[string]bool)
		}
		d.suffixes[suffix] = true
		if !lengths[len(suffix)] {
			lengths[len(suffix)] = true
			d.suffixLengths = append(d.suffixLengths, len(suffix))
		}
	}
	clear(d.patterns[len(rest):])
	d.patterns = rest
	if len(rest) == 0 {
		d.patterns = nil
	}
}

func (d DomainIndex) Empty() bool {
	return len(d.names) == 0 && len(d.unicodeNames) == 0 && len(d.patterns) == 0 && len(d.suffixes) == 0
}

func (d DomainIndex) Match(name string) bool {
	var key string
	if len(d.names) > 0 || len(d.suffixes) > 0 || len(d.patterns) > 0 {
		key = strings.ToLower(name)
	}
	if len(d.names) > 0 {
		part := key
		if _, ok := d.names[key]; ok {
			return true
		}
		for {
			_, suffix, found := strings.Cut(part, ".")
			if !found {
				break
			}
			if d.names[suffix] {
				return true
			}
			part = suffix
		}
	}
	for _, n := range d.suffixLengths {
		if n <= len(key) && d.suffixes[key[len(key)-n:]] {
			return true
		}
	}
	for _, pattern := range d.patterns {
		if matchWildcard(pattern, key) {
			return true
		}
	}
	for _, r := range d.unicodeNames {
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
