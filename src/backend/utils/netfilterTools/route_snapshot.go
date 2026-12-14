package netfilterTools

import (
	"fmt"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// Share one dump across all groups and subscriptions in a reconciliation.
// Keep only defaults. Main-table gateways are selected per interface.
type RouteSnapshot struct {
	tables map[routeKey][]netlink.Route
	main   map[routeKey][]netlink.Route
}

type routeKey struct{ family, index int }

func ReadRouteSnapshot() (*RouteSnapshot, error) {
	s := &RouteSnapshot{tables: make(map[routeKey][]netlink.Route), main: make(map[routeKey][]netlink.Route)}
	err := netlink.RouteListFilteredIter(nl.FAMILY_ALL, &netlink.Route{}, netlink.RT_FILTER_TABLE, func(r netlink.Route) bool {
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

// RefreshRoutes repairs only missing or changed defaults. A missing or
// down interface still needs the terminal blackhole, never a WAN fallback.
func (r *IPSetToLink) RefreshRoutes(iface netlink.Link, snapshot *RouteSnapshot) error {
	r.locker.Lock()
	defer r.locker.Unlock()
	if !r.enabled.Load() || r.direct || r.ifaceName == Blackhole {
		return nil
	}
	if iface != nil && iface.Attrs().Name != r.ifaceName {
		return fmt.Errorf("unexpected interface for %s", r.ifaceName)
	}
	return r.ensureRoutes(iface, snapshot)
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
