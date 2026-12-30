package netfilterTools

import (
	"errors"
	"fmt"
	"strings"

	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// CleanIPRules removes the policy rules and routing tables a previous instance
// left behind when it was killed. Our rules map fwmark N to table N, both from
// StartIdx up, and every table of ours holds a blackhole default route (see
// IPSetToLink.insertIPRoute). Only rules whose table has that route are touched:
// indexes are not contiguous, and a rule that merely looks similar may be foreign.
func (nh *Helper) CleanIPRules() error {
	rules, err := netlink.RuleList(nl.FAMILY_ALL)
	if err != nil {
		return fmt.Errorf("error while getting rules: %w", err)
	}

	var errs []error
	routesByTable := make(map[int][]netlink.Route)
	ours := make(map[int]bool)
	for i := range rules {
		rule := &rules[i]
		if rule.Mark == 0 || rule.Mark < nh.StartIdx || rule.Table != int(rule.Mark) {
			continue
		}

		isOurs, seen := ours[rule.Table]
		if !seen {
			routes, err := netlink.RouteListFiltered(nl.FAMILY_ALL, &netlink.Route{Table: rule.Table}, netlink.RT_FILTER_TABLE)
			if err != nil {
				errs = append(errs, fmt.Errorf("error while listing routes of table %d: %w", rule.Table, err))
				ours[rule.Table] = false
				continue
			}
			isOurs = hasOwnBlackholeRoute(routes)
			ours[rule.Table], routesByTable[rule.Table] = isOurs, routes
		}
		if !isOurs {
			continue
		}

		if err := netlink.RuleDel(rule); err != nil && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("error while deleting stale rule: %w", err))
		}
	}

	// The routes go only after all rules of the table (IPv4 and IPv6) are deleted.
	for table, routes := range routesByTable {
		if !ours[table] {
			continue
		}
		for i := range routes {
			if err := netlink.RouteDel(&routes[i]); err != nil && !errors.Is(err, unix.ESRCH) {
				errs = append(errs, fmt.Errorf("error while deleting stale route: %w", err))
			}
		}
	}
	return errors.Join(errs...)
}

// hasOwnBlackholeRoute reports whether the table holds the blackhole default
// route that marks it as ours.
func hasOwnBlackholeRoute(routes []netlink.Route) bool {
	for i := range routes {
		r := &routes[i]
		if r.Type != unix.RTN_BLACKHOLE || r.Priority != blackholeRouteMetric {
			continue
		}
		if r.Dst == nil {
			return true
		}
		if ones, _ := r.Dst.Mask.Size(); ones == 0 {
			return true
		}
	}
	return false
}

// listIPSets is replaced in tests.
var listIPSets = netlink.IpsetListAll

// CleanIPSets destroys the sets of a previous instance that did not get to
// remove them. It must run after CleanIPTables: a referenced set cannot be
// destroyed. DestroyUnusedIPSets tries again to remove a busy one.
func (nh *Helper) CleanIPSets() (err error) {
	// The listing parses every set in the system, foreign ones included, and
	// netlink's ipset code panics on an error that is not a plain errno. This
	// cleanup is optional, so that must not stop the daemon from starting.
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic while listing ipsets: %v", r)
		}
	}()

	sets, err := listIPSets()
	if err != nil {
		return fmt.Errorf("error while listing ipsets: %w", err)
	}

	var errs []error
	for _, set := range sets {
		if !strings.HasPrefix(set.SetName, nh.IpsetPrefix) {
			continue
		}
		errs = append(errs, nh.destroyIPSet(set.SetName))
	}
	return errors.Join(errs...)
}
