package magitrickle

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"magitrickle/constant"
	"magitrickle/utils/netfilterTools"

	"github.com/rs/zerolog/log"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// This is a request: SO_RCVBUF is still capped by net.core.rmem_max.
// Receive errors are handled by reconnecting and resynchronizing state.
const netlinkReceiveBufferSize = 1 << 20

func subscribeLinkUpdates() (chan netlink.LinkUpdate, chan struct{}, error) {
	linkUpdateChannel := make(chan netlink.LinkUpdate, 64)
	done := make(chan struct{})
	if err := netlink.LinkSubscribeWithOptions(linkUpdateChannel, done, netlink.LinkSubscribeOptions{
		ReceiveBufferSize: netlinkReceiveBufferSize,
		ErrorCallback: func(err error) {
			select {
			case <-done:
				return
			default:
				log.Warn().Err(err).Msg("netlink link receive error")
			}
		},
	}); err != nil {
		close(done)
		return nil, nil, fmt.Errorf("failed to subscribe to link updates: %w", err)
	}
	return linkUpdateChannel, done, nil
}

func subscribeAddrUpdates() (chan netlink.AddrUpdate, chan struct{}, error) {
	addrUpdateChannel := make(chan netlink.AddrUpdate, 64)
	done := make(chan struct{})
	if err := netlink.AddrSubscribeWithOptions(addrUpdateChannel, done, netlink.AddrSubscribeOptions{
		ReceiveBufferSize: netlinkReceiveBufferSize,
		ErrorCallback: func(err error) {
			select {
			case <-done:
				return
			default:
				log.Warn().Err(err).Msg("netlink address receive error")
			}
		},
	}); err != nil {
		close(done)
		return nil, nil, fmt.Errorf("failed to subscribe to addr updates: %w", err)
	}
	return addrUpdateChannel, done, nil
}

// A single interface coming up can produce many link and address events.
// Use the current kernel state once per affected interface, not stale payloads.
type networkChanges map[int]bool

func (c networkChanges) link(event netlink.LinkUpdate) {
	if event.Header.Type == unix.RTM_NEWLINK && event.Link != nil && event.Link.Attrs().Flags&net.FlagUp != 0 {
		c[event.Link.Attrs().Index] = true
	}
}

func (c networkChanges) addr(event netlink.AddrUpdate) {
	if event.NewAddr {
		c[event.LinkIndex] = true
	}
}

func (a *App) lanAddresses(allowMissing bool) ([]netlink.Addr, error) {
	var addresses []netlink.Addr
	for _, name := range a.Config().Link {
		link, err := netlink.LinkByName(name)
		if err != nil {
			var missing netlink.LinkNotFoundError
			if allowMissing && errors.As(err, &missing) {
				continue
			}
			return nil, fmt.Errorf("failed to find LAN interface: %w", err)
		}
		addrs, err := netlink.AddrList(link, nl.FAMILY_ALL)
		if err != nil {
			return nil, fmt.Errorf("failed to list LAN addresses: %w", err)
		}
		addresses = append(addresses, addrs...)
	}
	return addresses, nil
}

func keeneticBooting() bool {
	var info unix.Sysinfo_t
	return constant.Keenetic && unix.Sysinfo(&info) == nil && info.Uptime < 300
}

// During cold boot Entware can start before the LAN bridge exists. Wait
// inside the single, cancellable daemon instead of respawning it on stop.
func (a *App) startupLANAddresses(ctx context.Context, booting func() bool) ([]netlink.Addr, error) {
	for {
		addresses, err := a.lanAddresses(false)
		var missing netlink.LinkNotFoundError
		if !errors.As(err, &missing) || !booting() {
			return addresses, err
		}
		log.Warn().Err(err).Msg("waiting for LAN interface during boot")
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

func (a *App) refreshDNSRemap() error {
	if a.dnsOverrider == nil {
		return nil
	}
	addresses, err := a.lanAddresses(true)
	if err != nil {
		return err
	}
	if a.dnsOverrider.MatchesAddresses(addresses) {
		return nil
	}
	// A commit includes every table. Do not expose a partially assembled
	// mangle chain to the remap commit, or partial DNAT rules to the NDM hook.
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.dnsOverrider.UpdateAddresses(addresses)
}

// A nil batch reconciles everything after reconnect and once a minute.
// DHCP may install its gateway after the last address notification.
func (a *App) resyncNetworkState() error {
	return a.applyNetworkChanges(nil)
}

func (a *App) applyNetworkChanges(changes networkChanges) error {
	// Address removals and link deletions can also change the DNS remap.
	errs := []error{a.refreshDNSRemap()}
	if changes != nil && len(changes) == 0 {
		return errors.Join(errs...)
	}

	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	interfaces := make(map[string]netlink.Link)
	var snapshot *netfilterTools.RouteSnapshot
	for _, group := range a.ruleSetSnapshotLocked() {
		name := group.RouteInterface()
		if !group.Enabled() || !group.ConfiguredEnabled() || group.restoreState.Load() != nil ||
			name == netfilterTools.Blackhole || name == netfilterTools.Direct {
			continue
		}
		link, seen := interfaces[name]
		if !seen {
			var err error
			link, err = netlink.LinkByName(name)
			if err != nil {
				var missing netlink.LinkNotFoundError
				if !errors.As(err, &missing) {
					errs = append(errs, err)
					continue
				}
			}
			interfaces[name] = link
		}
		if changes != nil && (link == nil || !changes[link.Attrs().Index]) {
			continue
		}
		if snapshot == nil {
			var err error
			snapshot, err = netfilterTools.ReadRouteSnapshot()
			if err != nil {
				errs = append(errs, err)
				break
			}
		}
		if err := group.refreshRoutes(link, snapshot); err != nil {
			errs = append(errs, fmt.Errorf("refreshing routes for %s: %w", group.IDValue().String(), err))
		}
	}
	return errors.Join(errs...)
}
