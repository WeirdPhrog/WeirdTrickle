//go:build integration && linux

package magitrickle

import (
	"errors"
	"net/netip"
	"time"
)

func (g *RuleSet) AddSubnet(prefix netip.Prefix, until time.Time) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.Enabled() || !g.ConfiguredEnabled() {
		return nil
	}
	return g.addSubnet(prefix, until)
}

func (g *RuleSet) DelSubnet(prefix netip.Prefix) error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.Enabled() || !g.ConfiguredEnabled() {
		return nil
	}
	return g.ipset.Del(prefix)
}

func (g *RuleSet) ListSubnets() (addresses, error) {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.Enabled() || !g.ConfiguredEnabled() {
		return nil, nil
	}
	return g.ipset.List()
}

// countFamilies counts IPv4 and IPv6 entries in a listing.
func countFamilies(subnets addresses) (v4, v6 int) {
	for prefix := range subnets {
		if prefix.Addr().Is4() {
			v4++
		} else {
			v6++
		}
	}
	return v4, v6
}

func (g *RuleSet) Sync() error {
	g.locker.Lock()
	defer g.locker.Unlock()
	if !g.Enabled() || !g.ConfiguredEnabled() {
		return nil
	}
	return g.sync(false, false)
}

func disableRuleSets(ruleSets []*RuleSet) error {
	var errs []error
	for _, ruleSet := range ruleSets {
		if err := ruleSet.Disable(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
