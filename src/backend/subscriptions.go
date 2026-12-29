package magitrickle

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"time"

	"magitrickle/app"
	"magitrickle/models"
	"magitrickle/subscriptions"
	"magitrickle/utils/intID"
	"magitrickle/utils/netfilterTools"

	"github.com/rs/zerolog/log"
)

const subscriptionAutoUpdateTick = time.Minute

type subscriptionRetry struct {
	url   string
	delay time.Duration
	next  time.Time
}

// Caller holds subscriptionSyncMu. Retry fetch/apply failures without changing LastUpdate
// or the user's normal refresh interval; manual sync bypasses this backoff.
func (a *App) subscriptionFailed(id intID.ID, url string, now time.Time) {
	previous := a.subscriptionRetries[id]
	delay := time.Minute
	if previous.url == url {
		delay = min(max(time.Minute, previous.delay*2), 15*time.Minute)
	}
	if a.subscriptionRetries == nil {
		a.subscriptionRetries = make(map[intID.ID]subscriptionRetry)
	}
	a.subscriptionRetries[id] = subscriptionRetry{url: url, delay: delay, next: now.Add(delay)}
}

// Caller holds subscriptionSyncMu and stateMu. A download that was running
// meanwhile compares the counter and drops its list, which may be older. The
// revisions do not show this: they stay the same if the rules have not changed.
func (a *App) subscriptionSynced(id intID.ID) {
	delete(a.subscriptionRetries, id)
	if a.subscriptionSyncs == nil {
		a.subscriptionSyncs = make(map[intID.ID]uint64)
	}
	a.subscriptionSyncs[id]++
}

func (a *App) FetchSubscriptionList(ctx context.Context, url string) (string, error) {
	if a.subscriptionFetch != nil {
		return a.subscriptionFetch(ctx, url, a.Config().SubscriptionFetchInterface)
	}
	return subscriptions.FetchListWithInterface(ctx, url, a.Config().SubscriptionFetchInterface)
}

func (a *App) SetSubscriptionFetchInterface(name string) error {
	return a.setSubscriptionFetchInterface(name, cfgFileLocation)
}

func (a *App) setSubscriptionFetchInterface(name, filename string) error {
	if err := subscriptions.ValidateFetchInterface(name); err != nil {
		return err
	}
	a.configFileMu.Lock()
	defer a.configFileMu.Unlock()
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	previous := a.config.SubscriptionFetchInterface
	a.config.SubscriptionFetchInterface = name
	if err := a.saveConfigLocked(filename); err != nil {
		a.config.SubscriptionFetchInterface = previous
		return err
	}
	a.publishConfigLocked()
	return nil
}

func validateSubscription(sub *models.Subscription) error {
	if sub == nil {
		return fmt.Errorf("null subscription")
	}
	if sub.Interface == netfilterTools.Direct {
		// A direct exemption precedes both tiers and would override groups.
		return fmt.Errorf("subscription %s: direct routing is only available for groups", sub.ID)
	}
	return subscriptions.ValidateRules(sub.Rules)
}

func (a *App) syncSubscriptionRuleSetsLocked() error {
	for _, sub := range a.subscriptions {
		if err := validateSubscription(sub); err != nil {
			return err
		}
	}
	specs := subscriptions.BuildRuntimeRuleSets(a.subscriptions)
	a.publishDNSRulesLocked(specs)
	defer a.publishDNSRulesLocked(nil)
	next, err := a.reconcileRuleSets(a.subscriptionRuleSets, specs, true)
	if err == nil {
		a.subscriptionRuleSets = next
	}
	return err
}

func (a *App) StartSubscriptionAutoUpdate(ctx context.Context) {
	if a == nil {
		return
	}

	refresh := func() {
		// Stopping the service cancels the update, which is not a failure. A
		// joined error may also hold a routing failure, so do not use errors.Is.
		if _, err := a.syncDueSubscriptions(ctx, time.Now()); err != nil && err != ctx.Err() {
			log.Error().Err(err).Msg("failed to sync subscriptions")
		}
	}
	refresh()

	ticker := time.NewTicker(subscriptionAutoUpdateTick)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refresh()
		}
	}
}

// Caller holds stateMu.
func (a *App) subscriptionToSync(id intID.ID, urlOverride string, expected app.SubscriptionRevision) (*models.Subscription, string, error) {
	if expected.Value != "" && !expected.Matches(a.subscriptionRevision) {
		return nil, "", app.ErrListChanged
	}
	sub := findSubscriptionByID(a.subscriptions, id)
	if sub == nil {
		return nil, "", app.ErrSubscriptionNotFound
	}
	url := cmp.Or(urlOverride, sub.URL)
	if url == "" {
		return nil, "", app.ErrSubscriptionInvalid
	}
	return sub, url, nil
}

func (a *App) SyncSubscriptionByIDContext(ctx context.Context, id intID.ID, now time.Time, urlOverride string, expected app.SubscriptionRevision) (app.SubscriptionSyncResult, bool, error) {
	started := time.Now()
	a.stateMu.RLock()
	_, fetchURL, err := a.subscriptionToSync(id, urlOverride, expected)
	syncs := a.subscriptionSyncs[id]
	a.stateMu.RUnlock()
	if err != nil {
		return app.SubscriptionSyncResult{}, false, err
	}

	// Hold no locks: a server that does not answer must not block edits.
	list, fetchErr := a.FetchSubscriptionList(ctx, fetchURL)

	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()
	// The list may have been edited during the download. From here on only this
	// call can change it.
	a.stateMu.RLock()
	current, currentURL, err := a.subscriptionToSync(id, urlOverride, expected)
	synced := a.subscriptionSyncs[id] != syncs
	a.stateMu.RUnlock()
	if err != nil {
		return app.SubscriptionSyncResult{}, false, err
	}
	if currentURL != fetchURL || synced {
		return app.SubscriptionSyncResult{}, false, app.ErrListChanged
	}
	if fetchErr != nil {
		if ctx.Err() == nil {
			a.subscriptionFailed(id, fetchURL, now.Add(time.Since(started)))
		}
		return app.SubscriptionSyncResult{}, false, fmt.Errorf("%w: %v", app.ErrSubscriptionFetch, fetchErr)
	}
	refreshed, rulesChanged, err := subscriptions.PlanRefresh(current.Rules, list)
	if err != nil {
		a.subscriptionFailed(id, fetchURL, now.Add(time.Since(started)))
		return app.SubscriptionSyncResult{}, false, fmt.Errorf("%w: %v", app.ErrSubscriptionFetch, err)
	}
	nowSeconds := uint32(now.Unix())

	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	previous := *current
	urlChanged := current.URL != fetchURL
	current.URL = fetchURL
	current.LastCheck = nowSeconds
	// The first check of a source may return the rules already stored.
	firstCheck := urlChanged || current.LastUpdate == 0
	if firstCheck {
		current.LastUpdate = nowSeconds
	}

	if rulesChanged {
		current.Rules = refreshed
		current.LastUpdate = nowSeconds
		if err := a.syncSubscriptionRuleSetsLocked(); err != nil {
			a.subscriptionFailed(id, fetchURL, now.Add(time.Since(started)))
			*current = previous
			if rollbackErr := a.syncSubscriptionRuleSetsLocked(); rollbackErr != nil {
				return app.SubscriptionSyncResult{}, true, errors.Join(err, fmt.Errorf("failed to rollback subscription sync: %w", rollbackErr))
			}
			return app.SubscriptionSyncResult{}, true, err
		}
	}
	a.subscriptionSynced(id)

	if urlChanged || rulesChanged {
		a.subscriptionRevision = rand.Text()
	}
	return app.SubscriptionSyncResult{
		Revision:      a.subscriptionRevision,
		RulesRevision: current.RulesRevision,
		URL:           current.URL,
		LastUpdate:    current.LastUpdate,
		Rules:         current.Rules,
	}, firstCheck || rulesChanged || a.configSavePending.Load(), nil
}

func (a *App) syncDueSubscriptions(ctx context.Context, now time.Time) (bool, error) {
	return a.syncDueSubscriptionsTo(ctx, now, cfgFileLocation)
}

type subscriptionDownload struct {
	id       intID.ID
	url      string
	syncs    uint64 // subscriptionSyncs before the download
	err      error
	previous []*models.SubscriptionRule // the rules the list was compared with
	rules    []*models.SubscriptionRule // nil if the list has not changed them
}

func (a *App) syncDueSubscriptionsTo(ctx context.Context, now time.Time, filename string) (bool, error) {
	started := time.Now()
	var downloads []subscriptionDownload
	requested := make(map[intID.ID]bool)
	for {
		// The previous download may have taken long. Do not request a list that
		// has been removed, disabled, edited or synced since.
		item := a.nextDownload(now, requested)
		if item == nil {
			break
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
		requested[item.id] = true
		// Hold no locks: servers that do not answer must not block edits.
		list, err := a.FetchSubscriptionList(ctx, item.url)
		if err != nil {
			if ctx.Err() != nil && errors.Is(err, context.Canceled) {
				return false, ctx.Err()
			}
			log.Error().Err(err).Str("subscription", item.id.String()).Msg("failed to fetch subscription")
			item.err = err
		} else if !a.planDownload(item, list, now) {
			continue
		}
		downloads = append(downloads, *item)
	}
	if len(requested) == 0 {
		return false, nil
	}

	changed, err := a.applyDownloads(ctx, downloads, now, now.Add(time.Since(started)))
	a.savePendingConfig(filename)
	return changed, err
}

func (a *App) nextDownload(now time.Time, requested map[intID.ID]bool) *subscriptionDownload {
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	for _, sub := range a.subscriptions {
		if !subscriptions.IsDue(sub, now) || requested[sub.ID] {
			continue
		}
		if retry := a.subscriptionRetries[sub.ID]; retry.url == sub.URL && now.Before(retry.next) {
			continue
		}
		return &subscriptionDownload{id: sub.ID, url: sub.URL, syncs: a.subscriptionSyncs[sub.ID]}
	}
	return nil
}

// planDownload keeps only the difference, so the text of the list can be freed
// before the next download. It reports whether the subscription still needs it.
func (a *App) planDownload(item *subscriptionDownload, list string, now time.Time) bool {
	a.stateMu.RLock()
	sub := a.downloadTarget(item, now)
	if sub != nil {
		item.previous = sub.Rules
	}
	a.stateMu.RUnlock()
	if sub == nil {
		return false
	}
	// Rules are never changed in place, so no lock is needed.
	rules, changed, err := subscriptions.PlanRefresh(item.previous, list)
	if err != nil {
		log.Error().Err(err).Str("subscription", item.id.String()).Msg("invalid subscription rules; retaining the previous list")
		item.err = err
	} else if changed {
		item.rules = rules
	}
	return true
}

// Caller holds stateMu. The result is nil if the subscription was removed,
// disabled, synced or given another URL since the download started.
func (a *App) downloadTarget(item *subscriptionDownload, now time.Time) *models.Subscription {
	sub := findSubscriptionByID(a.subscriptions, item.id)
	if sub == nil || sub.URL != item.url || a.subscriptionSyncs[item.id] != item.syncs || !subscriptions.IsDue(sub, now) {
		return nil
	}
	return sub
}

// now is the time of the check, finished the end of the downloads.
func (a *App) applyDownloads(ctx context.Context, downloads []subscriptionDownload, now, finished time.Time) (bool, error) {
	// Every change of the subscriptions takes this lock.
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	// The service may have been stopped since the last download. Its rules are
	// about to be removed, so leave them and the saved lists as they are.
	if err := ctx.Err(); err != nil {
		return false, err
	}

	type refresh struct {
		sub      *models.Subscription
		previous models.Subscription
		changed  bool
	}
	var refreshed []refresh
	nowSeconds := uint32(now.Unix())
	anyChanged := false
	firstCheck := false
	for i := range downloads {
		item := &downloads[i]
		sub := a.downloadTarget(item, now)
		if sub == nil {
			continue
		}
		if item.err != nil {
			a.subscriptionFailed(item.id, item.url, finished)
			continue
		}
		if !slices.Equal(sub.Rules, item.previous) {
			// The rules were edited during a later download. The subscription
			// is still due, so the next check compares the list with them.
			continue
		}
		changed := item.rules != nil
		refreshed = append(refreshed, refresh{sub: sub, previous: *sub, changed: changed})
		sub.LastCheck = nowSeconds
		if sub.LastUpdate == 0 {
			sub.LastUpdate = nowSeconds
			firstCheck = true
		}
		if changed {
			sub.Rules = item.rules
			sub.LastUpdate = nowSeconds
			anyChanged = true
		}
	}

	if anyChanged {
		if err := a.syncSubscriptionRuleSetsLocked(); err != nil {
			for _, r := range refreshed {
				a.subscriptionFailed(r.sub.ID, r.sub.URL, finished)
				*r.sub = r.previous
			}
			if rollbackErr := a.syncSubscriptionRuleSetsLocked(); rollbackErr != nil {
				return true, errors.Join(err, fmt.Errorf("failed to rollback subscription sync: %w", rollbackErr))
			}
			return true, err
		}
		revision := rand.Text()
		for _, r := range refreshed {
			if r.changed {
				r.sub.RulesRevision = revision
			}
		}
		a.subscriptionRevision = app.SubscriptionSettingsRevision(a.subscriptionRevision) + "." + revision
	}
	for _, r := range refreshed {
		a.subscriptionSynced(r.sub.ID)
	}
	if anyChanged || firstCheck {
		a.configSavePending.Store(true)
	}
	return anyChanged, nil
}

func findSubscriptionByID(subs []*models.Subscription, id intID.ID) *models.Subscription {
	for _, sub := range subs {
		if sub != nil && sub.ID == id {
			return sub
		}
	}
	return nil
}
