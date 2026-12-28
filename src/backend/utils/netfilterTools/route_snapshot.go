package netfilterTools

import (
	"errors"
	"fmt"

	"github.com/rs/zerolog/log"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Share one dump across all groups and subscriptions in a reconciliation.
// Keep only defaults. Main-table gateways are selected per interface.
type RouteSnapshot struct {
	tables map[routeKey][]netlink.Route
	main   map[routeKey][]netlink.Route
	rules  map[ruleKey]bool
}

type routeKey struct{ family, index int }

type ruleKey struct {
	family, table int
	mark          uint32
}

func ReadRouteSnapshot() (*RouteSnapshot, error) {
	s := &RouteSnapshot{tables: make(map[routeKey][]netlink.Route), main: make(map[routeKey][]netlink.Route)}
	rules, err := netlink.RuleList(nl.FAMILY_ALL)
	if err != nil {
		return nil, fmt.Errorf("reading policy rules: %w", err)
	}
	s.rules = markRules(rules)
	err = netlink.RouteListFilteredIter(nl.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE, func(r netlink.Route) bool {
		if r.Dst != nil {
			if ones, _ := r.Dst.Mask.Size(); ones != 0 {
				return true
			}
		}
		if r.Table == unix.RT_TABLE_MAIN {
			key := routeKey{r.Family, r.LinkIndex}
			s.main[key] = append(s.main[key], r)
		} else if r.Priority == deviceRouteMetric || r.Priority == blackholeRouteMetric {
			key := routeKey{r.Family, r.Table}
			s.tables[key] = append(s.tables[key], r)
		}
		return true
	})
	if err != nil {
		return nil, fmt.Errorf("reading default routes: %w", err)
	}
	return s, nil
}

// markRules keeps the rules that send every packet with a mark to a table.
// A rule with any other selector does not replace one of ours.
func markRules(rules []netlink.Rule) map[ruleKey]bool {
	marks := make(map[ruleKey]bool)
	for _, rule := range rules {
		key := ruleKey{rule.Family, rule.Table, rule.Mark}
		if rule.Mask != nil && *rule.Mask == 0xffffffff {
			rule.Mask = nil
		}
		// What is left after these fields must be an empty rule.
		plain := netlink.NewRule()
		plain.Family, plain.Table, plain.Mark = rule.Family, rule.Table, rule.Mark
		plain.Priority, plain.Protocol, plain.Type = rule.Priority, rule.Protocol, rule.Type
		if rule.Mark != 0 && rule == *plain {
			marks[key] = true
		}
	}
	return marks
}

// RefreshRoutes repairs only missing or changed defaults and policy rules. A
// missing or down interface still needs the terminal blackhole, never a WAN
// fallback. Without its rule, marked traffic would silently use the main table.
func (r *IPSetToLink) RefreshRoutes(iface netlink.Link, snapshot *RouteSnapshot) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	if !r.enabled.Load() || r.direct {
		return nil
	}
	if iface != nil && iface.Attrs().Name != r.ifaceName {
		return fmt.Errorf("unexpected interface for %s", r.ifaceName)
	}
	return errors.Join(r.ensureRoutes(iface, snapshot), r.ensureIPRules(snapshot))
}

func (r *IPSetToLink) ensureIPRules(snapshot *RouteSnapshot) error {
	var errs []error
	for _, rule := range []*netlink.Rule{r.ip4Rule, r.ip6Rule} {
		if rule == nil || snapshot.rules[ruleKey{rule.Family, rule.Table, rule.Mark}] {
			continue
		}
		switch err := netlink.RuleAdd(rule); {
		case err == nil:
			log.Warn().Int("family", rule.Family).Int("table", rule.Table).Msg("restored missing ip rule")
		case !errors.Is(err, unix.EEXIST):
			errs = append(errs, fmt.Errorf("restoring policy rule for family %d: %w", rule.Family, err))
		}
	}
	return errors.Join(errs...)
}

func (s *RouteSnapshot) contains(want *netlink.Route) bool {
	routes := s.tables[routeKey{want.Family, want.Table}]
	for i := range routes {
		route := &routes[i]
		if route.Type == unix.RTN_UNICAST && route.Priority == want.Priority &&
			route.LinkIndex == want.LinkIndex && route.Gw.Equal(want.Gw) {
			return true
		}
	}
	return false
}
