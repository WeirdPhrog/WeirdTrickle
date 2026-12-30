package magitrickle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime/debug"
	"sync"
	"time"

	"magitrickle/api"
	"magitrickle/utils/dnsMITMProxy"
	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"github.com/vishvananda/netlink"
)

const firewallSettleDelay = time.Second

// Start запускает приложение (ядро)
func (a *App) Start(ctx context.Context) (err error) {
	a.stateMu.RLock()
	loadErr := a.configLoadErr
	a.publishConfigLocked()
	a.publishDNSRulesLocked(nil)
	a.stateMu.RUnlock()
	if loadErr != nil {
		return fmt.Errorf("cannot start with unreadable config: %w", loadErr)
	}
	if !a.enabled.CompareAndSwap(false, true) {
		return ErrAlreadyRunning
	}
	defer a.enabled.Store(false)

	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "panic: %v\n%s\n", r, debug.Stack())
			err = fmt.Errorf("panic: %v", r)
		}
	}()

	a.setupLogging()
	newCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	a.dnsMITM = dnsMITMProxy.NewDNSMITMProxy(
		a.Config().DNSProxy.Upstream.HostPort(),
		a.Config().DNSProxy.MaxIdleConns,
		a.Config().DNSProxy.MaxConcurrent,
		a.Config().DNSProxy.Timeout,
	)
	a.dnsMITM.RequestHook = a.dnsRequestHook
	a.dnsMITM.ResponseHook = a.dnsResponseHook
	defer func() {
		if a.dnsMITM != nil {
			_ = a.dnsMITM.Close()
		}
	}()

	a.recordsCache = recordsCache.New()
	a.recordsCache.StartCleanup(newCtx, 30*time.Second)

	nfh, err := netfilterTools.New(a.Config().Netfilter.IPTables.ChainPrefix, a.Config().Netfilter.IPSet.TablePrefix, a.Config().Netfilter.DisableIPv4, a.Config().Netfilter.DisableIPv6, a.Config().Netfilter.StartMarkTableIndex)
	if err != nil {
		return fmt.Errorf("netfilter helper init fail: %w", err)
	}
	// Wait before changing the firewall. Later notifications are consumed
	// by the regular event loop once startup has completed.
	links := &networkSubscription[netlink.LinkUpdate]{subscribe: subscribeLinkUpdates, name: "links"}
	links.connect()
	defer links.close()
	lanDeadline := time.Now().Add(time.Minute)
	if !a.Config().DNSProxy.DisableRemap53 {
		if _, err := a.startupLANAddresses(newCtx, links, lanDeadline); err != nil {
			return err
		}
	}
	if newCtx.Err() != nil {
		return newCtx.Err()
	}
	a.nfHelper = nfh
	finishStartupRetries := iptables.StartupRetries(newCtx, nfh.IPTables4, nfh.IPTables6)
	if err := nfh.DropUnavailableIPv6(); err != nil {
		return err
	}

	for _, ipt := range []*iptables.IPTables{a.nfHelper.IPTables4, a.nfHelper.IPTables6} {
		if ipt == nil {
			continue
		}
		ipt.RegisterChainPatch("filter", "FORWARD")
		ipt.RegisterChainPatch("mangle", "PREROUTING")
		ipt.RegisterChainPatch("nat", "PREROUTING")
		ipt.RegisterChainPatch("nat", "POSTROUTING")
	}

	if err := a.nfHelper.CleanIPTables(); err != nil {
		return fmt.Errorf("failed to clear iptables: %w", err)
	}
	// Clients are sent to the DNS proxy until the redirect is removed, so its
	// listeners must outlive ctx.
	dnsCtx, stopDNS := context.WithCancel(context.WithoutCancel(ctx))
	defer a.cleanupRouting(stopDNS)
	// Not fatal: new rule sets skip the names and indexes still taken, so a leftover is only clutter.
	if err := a.nfHelper.CleanIPSets(); err != nil {
		log.Warn().Err(err).Msg("failed to clear stale ipsets")
	}
	if err := a.nfHelper.CleanIPRules(); err != nil {
		log.Warn().Err(err).Msg("failed to clear stale ip rules")
	}
	if err := a.nfHelper.InitRouting(); err != nil {
		return err
	}

	addresses := &networkSubscription[netlink.AddrUpdate]{subscribe: subscribeAddrUpdates, name: "addresses"}
	addresses.connect()
	defer addresses.close()

	// Later address changes reach the guard through the event loop. It also
	// repeats a failed attempt.
	guardErr := a.nfHelper.InitEgressGuard()

	errChan := make(chan error, 4)

	if !a.Config().DNSProxy.DisableRemap53 {
		// Read again after the address subscription is active. The LAN may
		// have acquired addresses while the firewall was being initialized.
		interfaceAddrs, err := a.startupLANAddresses(newCtx, links, lanDeadline)
		if err != nil {
			return err
		}
		a.dnsOverrider = a.nfHelper.PortRemap("DNSOR", 53, a.Config().DNSProxy.Host.Port, interfaceAddrs)
		if err := a.dnsOverrider.Enable(); err != nil {
			return fmt.Errorf("failed to override DNS: %w", err)
		}
	}

	// Nothing restarts the service after a failed start, so one group without a
	// reachable gateway must not stop all others. Later edits report the error.
	a.nfHelper.Starting = true
	for _, group := range a.ruleSetSnapshot() {
		if newCtx.Err() != nil {
			return newCtx.Err()
		}
		if err := group.Enable(); err != nil {
			return fmt.Errorf("failed to enable group: %w", err)
		}
	}
	a.nfHelper.Starting = false
	if err := newCtx.Err(); err != nil {
		return err
	}
	finishStartupRetries()
	// Bind both DNS ports before publishing the local readiness socket.
	if err := a.startDNSListeners(dnsCtx); err != nil {
		return fmt.Errorf("start DNS proxy: %w", err)
	}
	httpServer, err := api.SetupHTTP(newCtx, a, errChan)
	if err != nil {
		return fmt.Errorf("setup http fail: %w", err)
	}
	if httpServer != nil {
		defer httpServer.Close()
	}
	unixServer, err := api.SetupUnixSocket(newCtx, a, errChan)
	if err != nil {
		return fmt.Errorf("setup unix socket fail: %w", err)
	}
	defer unixServer.Close()
	// Hooks fired before the socket existed were lost. Check the rules once more.
	a.repairFirewall()
	a.ready.Store(true)
	var background sync.WaitGroup
	background.Go(func() { a.StartSubscriptionAutoUpdate(newCtx) })
	background.Go(func() { a.retryConfigSaves(newCtx) })
	defer func() {
		a.ready.Store(false)
		cancel()
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if httpServer != nil {
			_ = httpServer.Shutdown(shutdownCtx)
		}
		_ = unixServer.Shutdown(shutdownCtx)
		background.Wait()
	}()

	restoreTicker := time.NewTicker(time.Minute)
	defer restoreTicker.Stop()
	var networkRepair networkRetry
	defer networkRepair.clear()
	recordNetworkError := func(err error) {
		if err != nil {
			log.Error().Err(err).Msg("network state repair failed; retaining routing and retrying")
			networkRepair.fail()
		}
	}
	recordNetworkError(guardErr)
	repairNetwork := func() {
		if err := a.resyncNetworkState(); err != nil {
			recordNetworkError(err)
		} else {
			networkRepair.clear()
		}
	}
	// One rebuild fires several hooks. Check once, shortly after the first.
	var firewallSettled <-chan time.Time
	applyBatch := func(changes networkChanges) {
		links.drain(changes.link)
		addresses.drain(changes.addr)
		recordNetworkError(a.applyNetworkChanges(changes))
	}
	for {
		select {
		case event, ok := <-links.updates:
			if !ok {
				links.lost()
				continue
			}
			links.retry.clear()
			changes := make(networkChanges)
			changes.link(event)
			applyBatch(changes)
		case event, ok := <-addresses.updates:
			if !ok {
				addresses.lost()
				continue
			}
			addresses.retry.clear()
			changes := make(networkChanges)
			changes.addr(event)
			applyBatch(changes)
		case <-links.retry.ready:
			links.retry.fired()
			if links.connect() {
				repairNetwork()
			}
		case <-addresses.retry.ready:
			addresses.retry.fired()
			if addresses.connect() {
				repairNetwork()
			}
		case <-networkRepair.ready:
			networkRepair.fired()
			repairNetwork()
		case <-a.firewallRebuilt:
			if firewallSettled == nil {
				firewallSettled = time.After(firewallSettleDelay)
			}
		case <-firewallSettled:
			firewallSettled = nil
			repairNetwork()
		case err := <-errChan:
			return err
		case <-restoreTicker.C:
			repairNetwork()
			if err := a.nfHelper.DestroyUnusedIPSets(); err != nil {
				log.Debug().Err(err).Msg("unused ipsets are still busy")
			}
			if err := a.retryRoutingRestores(time.Now()); err != nil {
				log.Error().Err(err).Msg("failed to restore suspended routing; will retry")
			}
		case <-ctx.Done():
			return nil
		}
	}
}

func (a *App) cleanupRouting(stopDNS func()) {
	defer func() {
		if err := a.nfHelper.CleanIPTables(); err != nil {
			log.Error().Err(err).Msg("failed to remove iptables rules on shutdown")
		}
		stopDNS()
	}()
	// Wait for a running reload: it must neither add rules from here on nor use
	// up the shared retry budget. Answers for routed domains need the same lock,
	// so do not block its readers or hold it while waiting for the firewall.
	a.stateMu.RLock()
	iptables.CleanupRetries(a.nfHelper.IPTables4, a.nfHelper.IPTables6)
	a.stateMu.RUnlock()
	var err error
	if a.dnsOverrider != nil {
		// Unlink port 53 before group removal can exhaust the budget.
		err = a.dnsOverrider.Disable()
	}
	if err == nil {
		stopDNS() // Otherwise keep answering until the last attempt above.
	}
	a.stateMu.RLock()
	sets := append(a.ruleSetSnapshotLocked(), a.droppedRuleSets...)
	a.stateMu.RUnlock()
	for _, group := range sets {
		_ = group.Disable()
	}
	if err := a.nfHelper.DestroyUnusedIPSets(); err != nil {
		log.Warn().Err(err).Msg("some ipsets are busy; the next start removes them")
	}
}

func (a *App) ForceCommitIPTables() error {
	// The firmware may have changed policy routing too. The event loop checks it.
	a.requestNetworkRepair()
	err := a.commitIPTables()
	if err != nil {
		// The check above may have finished during the retries of this commit.
		a.requestNetworkRepair()
	}
	return err
}

func (a *App) requestNetworkRepair() {
	select {
	case a.firewallRebuilt <- struct{}{}:
	default:
	}
}

// repairFirewall makes the event loop commit the rules again.
func (a *App) repairFirewall() {
	a.firewallDirty.Store(true)
	a.requestNetworkRepair()
}

// Nothing else would notice rules that a failed hook left missing: network
// checks do not read iptables, and the next hook may be hours away.
func (a *App) reapplyFirewall() error {
	if !a.firewallDirty.Swap(false) {
		return nil
	}
	if err := a.commitIPTables(); err != nil {
		return err
	}
	// The firewall works again, so whatever its failure has suspended need not
	// wait for the timer.
	if err := a.restoreSuspended(); err != nil {
		log.Error().Err(err).Msg("failed to restore suspended routing; will retry")
	}
	return nil
}

func (a *App) commitIPTables() error {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	if a.nfHelper == nil {
		return nil
	}
	// A failure in one family must not leave the other without its rules.
	var errs []error
	for _, ipt := range []*iptables.IPTables{a.nfHelper.IPTables4, a.nfHelper.IPTables6} {
		if ipt == nil {
			continue
		}
		if err := ipt.Commit(); err != nil {
			a.firewallDirty.Store(true)
			errs = append(errs, fmt.Errorf("failed to commit iptables rules: %w", err))
		}
	}
	if len(errs) == 0 {
		a.routingOrderPending.Store(false)
	}
	return errors.Join(errs...)
}

func (a *App) setupLogging() {
	switch a.Config().LogLevel {
	case "trace":
		zerolog.SetGlobalLevel(zerolog.TraceLevel)
	case "debug":
		zerolog.SetGlobalLevel(zerolog.DebugLevel)
	case "info":
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	case "warn":
		zerolog.SetGlobalLevel(zerolog.WarnLevel)
	case "error":
		zerolog.SetGlobalLevel(zerolog.ErrorLevel)
	case "fatal":
		zerolog.SetGlobalLevel(zerolog.FatalLevel)
	case "panic":
		zerolog.SetGlobalLevel(zerolog.PanicLevel)
	case "nolevel":
		zerolog.SetGlobalLevel(zerolog.NoLevel)
	case "disabled":
		zerolog.SetGlobalLevel(zerolog.Disabled)
	default:
		zerolog.SetGlobalLevel(zerolog.InfoLevel)
	}
}
