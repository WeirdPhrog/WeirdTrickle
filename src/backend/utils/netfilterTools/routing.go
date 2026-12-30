package netfilterTools

import (
	"fmt"
	"slices"

	"magitrickle/utils/iptables"
)

// routingTier is a chain whose last matching rule set decides. Direct sets are
// not part of a tier; their exemptions live in ROUTE.
type routingTier struct {
	order  []string        // may name sets that are not linked yet
	linked map[string]bool // sets that belong to the desired firewall state
}

func (nh *Helper) tierChain(subscription bool) string {
	if subscription {
		return nh.ChainPrefix + "SUBS"
	}
	return nh.ChainPrefix + "GROUPS"
}

// PlanRoutingOrder sets the order of a tier without a commit: a set that is
// linked later takes its place at once. Linked sets move with the next commit.
func (nh *Helper) PlanRoutingOrder(keys []string, subscription bool) {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	tier := nh.tierLocked(nh.tierChain(subscription))
	order := slices.Clone(keys)
	for _, key := range tier.order {
		if tier.linked[key] && !slices.Contains(order, key) {
			order = append(order, key)
		}
	}
	tier.order = order
}

// SetRoutingOrder preserves last-match priority when lists are reordered. The
// table commit is atomic.
func (nh *Helper) SetRoutingOrder(keys []string, subscription bool) error {
	nh.PlanRoutingOrder(keys, subscription)
	return nh.apply(func(ipt *iptables.IPTables) error {
		nh.mu.Lock()
		defer nh.mu.Unlock()
		return nh.stageTierLocked(ipt, nh.tierChain(subscription))
	})
}

func (nh *Helper) tierLocked(chain string) *routingTier {
	tier := nh.tiers[chain]
	if tier == nil {
		if nh.tiers == nil {
			nh.tiers = make(map[string]*routingTier)
		}
		tier = &routingTier{linked: make(map[string]bool)}
		nh.tiers[chain] = tier
	}
	return tier
}

func (nh *Helper) stageTierLocked(ipt *iptables.IPTables, chain string) error {
	if err := ipt.RegisterChainOverride("mangle", chain); err != nil {
		return err
	}
	tier := nh.tierLocked(chain)
	for _, key := range tier.order {
		if !tier.linked[key] {
			continue
		}
		if err := ipt.Append("mangle", chain, "-m", "set", "--match-set", nh.IpsetPrefix+key+setSuffix(ipt), "dst", "-j", nh.ChainPrefix+key); err != nil {
			return err
		}
	}
	return nil
}

// stageTierLink adds a set to its tier, at the end unless its place is planned,
// or removes it.
func (nh *Helper) stageTierLink(ipt *iptables.IPTables, chain, key string, linked bool) error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	tier := nh.tierLocked(chain)
	if linked {
		tier.linked[key] = true
		if !slices.Contains(tier.order, key) {
			tier.order = append(tier.order, key)
		}
	} else if tier.linked[key] { // otherwise its place may already be planned
		delete(tier.linked, key)
		tier.order = slices.DeleteFunc(tier.order, func(k string) bool { return k == key })
	}
	return nh.stageTierLocked(ipt, chain)
}

// InitRouting installs fixed routing tiers. MARK is not terminal: groups run
// last so an explicit group overrides subscriptions, regardless of when either
// rule set is enabled or refreshed. Ordering within each tier is unchanged.
// Call once after CleanIPTables, before enabling any rule sets.
func (nh *Helper) InitRouting() error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	direct := nh.directSetNamesLocked()
	for _, ipt := range []*iptables.IPTables{nh.IPTables4, nh.IPTables6} {
		if ipt == nil {
			continue
		}
		for _, suffix := range []string{"ROUTE", "SUBS", "GROUPS"} {
			if err := ipt.RegisterChainOverride("mangle", nh.ChainPrefix+suffix); err != nil {
				return err
			}
		}
		if err := nh.appendRouteRules(ipt, direct); err != nil {
			return err
		}
		// The router's own loopback traffic is never routed, even if a DNS
		// answer put 127.0.0.1 or ::1 into a set.
		if err := ipt.Append("mangle", "PREROUTING", "!", "-i", "lo", "-j", nh.ChainPrefix+"ROUTE"); err != nil {
			return err
		}
		if err := ipt.Commit(); err != nil {
			return fmt.Errorf("failed to initialize routing chains: %w", err)
		}
	}
	return nil
}

// Direct sets are exempted before both tiers, so their traffic keeps the
// router's own marks and routing even if a subscription or group also matches.
func (nh *Helper) appendRouteRules(ipt *iptables.IPTables, direct []string) error {
	routing := nh.ChainPrefix + "ROUTE"
	// Reply packets keep their existing marks. Check once for all rule sets.
	if err := ipt.Append("mangle", routing, "-m", "conntrack", "--ctdir", "REPLY", "-j", "RETURN"); err != nil {
		return err
	}
	for _, name := range direct {
		if err := ipt.Append("mangle", routing, "-m", "set", "--match-set", name+setSuffix(ipt), "dst", "-j", "RETURN"); err != nil {
			return err
		}
	}
	for _, suffix := range []string{"SUBS", "GROUPS"} {
		if err := ipt.Append("mangle", routing, "-j", nh.ChainPrefix+suffix); err != nil {
			return err
		}
	}
	return nil
}

// directState tracks an enabled direct set. A suspended set has no exemption.
type directState int

const (
	directAbsent directState = iota
	directSuspended
	directActive
)

// setDirect records a direct set's state and rewrites ROUTE atomically per
// family. A failed rewrite restores the previous state, but a failed removal
// stays staged like that of any other link. ROUTE is rewritten even when the
// state is unchanged: after a partial failure one family may still differ, and
// an unchanged commit is a no-op.
func (nh *Helper) setDirect(ipsetName string, state directState) error {
	nh.mu.Lock()
	defer nh.mu.Unlock()
	previous := nh.directSets[ipsetName]
	if nh.directSets == nil {
		nh.directSets = make(map[string]directState)
	}
	setFlag := func(state directState) {
		if state == directAbsent {
			delete(nh.directSets, ipsetName)
		} else {
			nh.directSets[ipsetName] = state
		}
	}
	apply := func() error {
		direct := nh.directSetNamesLocked()
		return nh.apply(func(ipt *iptables.IPTables) error {
			if err := ipt.RegisterChainOverride("mangle", nh.ChainPrefix+"ROUTE"); err != nil {
				return err
			}
			if err := nh.appendRouteRules(ipt, direct); err != nil {
				return err
			}
			return nh.stageGuardLocked(ipt)
		})
	}
	setFlag(state)
	if err := apply(); err != nil {
		if state == directAbsent {
			return err
		}
		setFlag(previous)
		if restoreErr := apply(); restoreErr != nil {
			return fmt.Errorf("%w (restoring routing exemptions: %v)", err, restoreErr)
		}
		return err
	}
	return nil
}

// Names of direct sets whose exemption is active.
func (nh *Helper) directSetNamesLocked() []string {
	names := make([]string, 0, len(nh.directSets))
	for name, state := range nh.directSets {
		if state == directActive {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func setSuffix(ipt *iptables.IPTables) string {
	if ipt.Proto() == iptables.ProtocolIPv6 {
		return "_6"
	}
	return "_4"
}
