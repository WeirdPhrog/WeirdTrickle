package netfilterTools

import (
	"errors"
	"fmt"
	"sync"

	"magitrickle/utils/iptables"

	"github.com/rs/zerolog/log"
)

// Metrics of the routes in every routing table of ours. The blackhole route
// also marks a table as ours for the startup cleanup.
const (
	deviceRouteMetric    = 10
	blackholeRouteMetric = 20
)

// minPrefixLen is the shortest chain and ipset prefix accepted. The startup
// cleanup deletes everything that starts with the prefix, so an empty or very
// short one would take foreign chains and sets with it.
const minPrefixLen = 3

type Helper struct {
	ChainPrefix string
	IpsetPrefix string
	IPTables4   *iptables.IPTables
	IPTables6   *iptables.IPTables

	StartIdx uint32

	// Starting lets a rule set start without a route to its interface. Set only
	// before anything else can edit rule sets.
	Starting bool

	mu         sync.Mutex             // protects the fields below
	directSets map[string]directState // ipset base names of enabled direct rule sets
	guard      egressGuard
}

func New(chainPrefix, ipsetPrefix string, disableIPv4, disableIPv6 bool, startIdx uint32) (*Helper, error) {
	if len(chainPrefix) < minPrefixLen {
		return nil, fmt.Errorf("chain prefix %q is too short: at least %d characters required", chainPrefix, minPrefixLen)
	}
	if len(ipsetPrefix) < minPrefixLen {
		return nil, fmt.Errorf("ipset prefix %q is too short: at least %d characters required", ipsetPrefix, minPrefixLen)
	}

	var ipt4, ipt6 *iptables.IPTables

	if !disableIPv4 {
		ipt4 = iptables.NewIPTables(iptables.NewRealIPTables())
	}

	if !disableIPv6 {
		ipt6 = iptables.NewIPTables(iptables.NewRealIP6Tables())
	}

	return &Helper{
		ChainPrefix: chainPrefix,
		IpsetPrefix: ipsetPrefix,
		IPTables4:   ipt4,
		IPTables6:   ipt6,
		StartIdx:    startIdx,
		guard:       egressGuard{table: egressGuardTable},
	}, nil
}

// DropUnavailableIPv6 continues with IPv4 alone when the router has no
// ip6tables or lacks a table: old kernels have no IPv6 NAT, and firmware may
// omit the whole component. Any other failure must stop the startup, because
// IPv6 would stay unrouted until the next one. Call before the first rule or
// set is created.
func (nh *Helper) DropUnavailableIPv6() error {
	if nh.IPTables6 == nil {
		return nil
	}
	err := nh.IPTables6.Probe("filter", "mangle", "nat")
	if err == nil {
		return nil
	}
	if !errors.Is(err, iptables.ErrUnavailable) {
		return fmt.Errorf("failed to check ip6tables: %w", err)
	}
	if nh.IPTables4 == nil {
		return fmt.Errorf("ip6tables is unavailable and IPv4 is disabled: %w", err)
	}
	log.Warn().Err(err).Msg("ip6tables is unavailable; IPv6 traffic will not be routed")
	nh.IPTables6 = nil
	return nil
}
