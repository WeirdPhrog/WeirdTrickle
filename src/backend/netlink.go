package magitrickle

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"time"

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
			return nil, fmt.Errorf("failed to find LAN interface %q: %w", name, err)
		}
		addrs, err := netlink.AddrList(link, nl.FAMILY_ALL)
		if err != nil {
			return nil, fmt.Errorf("failed to list LAN addresses: %w", err)
		}
		addresses = append(addresses, addrs...)
	}
	return addresses, nil
}

func (a *App) anyLANInterface() bool {
	return slices.ContainsFunc(a.Config().Link, func(name string) bool {
		_, err := netlink.LinkByName(name)
		return err == nil
	})
}

// Subscribe before the first lookup so creating the bridge between the
// lookup and select cannot be missed. Never extend the deadline on events.
func (a *App) startupLANAddresses(ctx context.Context, links *networkSubscription[netlink.LinkUpdate], deadline time.Time) ([]netlink.Addr, error) {
	addresses, err := a.lanAddresses(false)
	var missing netlink.LinkNotFoundError
	if !errors.As(err, &missing) {
		return addresses, err
	}
	log.Warn().Err(err).Msg("waiting for configured LAN interfaces")
	timeout := time.NewTimer(time.Until(deadline))
	defer timeout.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout.C:
			// A subscription may have been unavailable for the entire wait.
			addresses, err = a.lanAddresses(false)
			if errors.As(err, &missing) && a.anyLANInterface() {
				// Do not leave the other networks without DNS and routing. If the
				// interface appears later, its address event adds it.
				log.Warn().Err(err).Msg("starting without the missing LAN interfaces")
				return a.lanAddresses(true)
			}
			return addresses, err
		case _, ok := <-links.updates:
			if !ok {
				links.lost()
			} else {
				links.retry.clear()
				links.drain(func(netlink.LinkUpdate) {})
			}
		case <-links.retry.ready:
			links.retry.fired()
			links.connect()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		addresses, err = a.lanAddresses(false)
		if !errors.As(err, &missing) {
			return addresses, err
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

func (a *App) refreshEgressGuard() error {
	if a.nfHelper == nil {
		return nil
	}
	if outdated, err := a.nfHelper.EgressGuardOutdated(); err != nil || !outdated {
		return err
	}
	a.stateMu.Lock() // See refreshDNSRemap.
	defer a.stateMu.Unlock()
	return a.nfHelper.RefreshEgressGuard()
}

func (a *App) enableEgressGuard() error {
	if a.nfHelper == nil || !a.nfHelper.EgressGuardPending() {
		return nil
	}
	a.stateMu.Lock() // See refreshDNSRemap.
	defer a.stateMu.Unlock()
	return a.nfHelper.InitEgressGuard()
}

// A nil batch reconciles everything after reconnect and once a minute.
// DHCP may install its gateway after the last address notification.
func (a *App) resyncNetworkState() error {
	return errors.Join(a.reapplyFirewall(), a.enableEgressGuard(), a.applyNetworkChanges(nil))
}

func (a *App) applyNetworkChanges(changes networkChanges) error {
	// Address removals and link deletions can also change these two.
	errs := []error{a.refreshDNSRemap(), a.refreshEgressGuard()}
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
			name == netfilterTools.Direct {
			continue
		}
		link, seen := interfaces[name]
		if !seen && name != netfilterTools.Blackhole {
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
