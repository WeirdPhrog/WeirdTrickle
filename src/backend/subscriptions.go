package magitrickle

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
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

func (a *App) SyncSubscriptionByIDContext(ctx context.Context, id intID.ID, now time.Time, urlOverride string, expected app.SubscriptionRevision) (app.SubscriptionSyncResult, bool, error) {
	started := time.Now()
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()

	a.stateMu.RLock()
	if expected.Value != "" && !expected.Matches(a.subscriptionRevision) {
		a.stateMu.RUnlock()
		return app.SubscriptionSyncResult{}, false, app.ErrListChanged
	}
	sub := findSubscriptionByID(a.subscriptions, id)
	if sub == nil {
		a.stateMu.RUnlock()
		return app.SubscriptionSyncResult{}, false, app.ErrSubscriptionNotFound
	}
	fetchURL := urlOverride
	if fetchURL == "" {
		fetchURL = sub.URL
	}
	existingRules := sub.Rules
	a.stateMu.RUnlock()

	if fetchURL == "" {
		return app.SubscriptionSyncResult{}, false, app.ErrSubscriptionInvalid
	}

	list, err := a.FetchSubscriptionList(ctx, fetchURL)
	if err != nil {
		if ctx.Err() == nil {
			a.subscriptionFailed(id, fetchURL, now.Add(time.Since(started)))
		}
		return app.SubscriptionSyncResult{}, false, fmt.Errorf("%w: %v", app.ErrSubscriptionFetch, err)
	}
	refreshed, rulesChanged, err := subscriptions.PlanRefresh(existingRules, list)
	if err != nil {
		a.subscriptionFailed(id, fetchURL, now.Add(time.Since(started)))
		return app.SubscriptionSyncResult{}, false, fmt.Errorf("%w: %v", app.ErrSubscriptionFetch, err)
	}
	nowSeconds := uint32(now.Unix())

	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	current := findSubscriptionByID(a.subscriptions, id)
	if current == nil {
		return app.SubscriptionSyncResult{}, false, app.ErrSubscriptionNotFound
	}

	urlChanged := current.URL != fetchURL
	prevURL := current.URL
	prevLastCheck := current.LastCheck
	prevLastUpdate := current.LastUpdate
	prevRules := current.Rules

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
			current.URL = prevURL
			current.LastCheck = prevLastCheck
			current.LastUpdate = prevLastUpdate
			current.Rules = prevRules
			if rollbackErr := a.syncSubscriptionRuleSetsLocked(); rollbackErr != nil {
				return app.SubscriptionSyncResult{}, true, errors.Join(err, fmt.Errorf("failed to rollback subscription sync: %w", rollbackErr))
			}
			return app.SubscriptionSyncResult{}, true, err
		}
	}
	delete(a.subscriptionRetries, id)

	if urlChanged || rulesChanged {
		a.subscriptionRevision = rand.Text()
	}
	return app.SubscriptionSyncResult{
		Revision:      a.subscriptionRevision,
		RulesRevision: current.RulesRevision,
		URL:           current.URL,
		LastUpdate:    current.LastUpdate,
		Rules:         current.Rules,
	}, firstCheck || rulesChanged || a.subscriptionSavePending.Load(), nil
}

func (a *App) syncDueSubscriptions(ctx context.Context, now time.Time) (bool, error) {
	return a.syncDueSubscriptionsTo(ctx, now, cfgFileLocation)
}

func (a *App) syncDueSubscriptionsTo(ctx context.Context, now time.Time, filename string) (bool, error) {
	started := time.Now()
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()

	// Persist the latest snapshot once per scheduler tick, even when no
	// feed is due. Successful manual saves and reloads clear the flag too.
	defer func() {
		if a.subscriptionSavePending.Load() {
			if err := a.saveConfig(filename); err != nil {
				log.Error().Err(err).Msg("failed to save subscriptions; will retry")
			}
		}
	}()

	type dueRef struct {
		id            intID.ID
		url           string
		existingRules []*models.SubscriptionRule
	}

	a.stateMu.RLock()
	var due []dueRef
	for _, sub := range a.subscriptions {
		if !subscriptions.IsDue(sub, now) {
			continue
		}
		if retry := a.subscriptionRetries[sub.ID]; retry.url == sub.URL && now.Before(retry.next) {
			continue
		}
		due = append(due, dueRef{
			id:            sub.ID,
			url:           sub.URL,
			existingRules: sub.Rules,
		})
	}
	a.stateMu.RUnlock()

	if len(due) == 0 {
		return false, nil
	}

	type planResult struct {
		id        intID.ID
		url       string
		refreshed []*models.SubscriptionRule
		changed   bool
	}
	plans := make([]planResult, 0, len(due))
	for _, item := range due {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		list, err := a.FetchSubscriptionList(ctx, item.url)
		if err != nil {
			if ctx.Err() == nil {
				a.subscriptionFailed(item.id, item.url, now.Add(time.Since(started)))
			} else if errors.Is(err, context.Canceled) {
				return false, ctx.Err()
			}
			log.Error().Err(err).Str("subscription", item.id.String()).Msg("failed to fetch subscription")
			continue
		}
		refreshed, changed, err := subscriptions.PlanRefresh(item.existingRules, list)
		if err != nil {
			a.subscriptionFailed(item.id, item.url, now.Add(time.Since(started)))
			log.Error().Err(err).Str("subscription", item.id.String()).Msg("invalid subscription rules; retaining the previous list")
			continue
		}
		plans = append(plans, planResult{
			id:        item.id,
			url:       item.url,
			refreshed: refreshed,
			changed:   changed,
		})
	}

	if len(plans) == 0 {
		return false, nil
	}

	nowSeconds := uint32(now.Unix())

	type rollbackEntry struct {
		sub        *models.Subscription
		rules      []*models.SubscriptionRule
		lastCheck  uint32
		lastUpdate uint32
		changed    bool
	}

	a.stateMu.Lock()
	// The service may have been stopped since the last download. Its rules are
	// about to be removed, so leave them and the saved lists as they are.
	if err := ctx.Err(); err != nil {
		a.stateMu.Unlock()
		return false, err
	}

	var rollback []rollbackEntry
	anyChanged := false
	firstCheck := false

	for _, p := range plans {
		sub := findSubscriptionByID(a.subscriptions, p.id)
		if sub == nil {
			continue
		}
		rollback = append(rollback, rollbackEntry{
			sub:        sub,
			rules:      sub.Rules,
			lastCheck:  sub.LastCheck,
			lastUpdate: sub.LastUpdate,
			changed:    p.changed,
		})
		sub.LastCheck = nowSeconds
		if sub.LastUpdate == 0 {
			sub.LastUpdate = nowSeconds
			firstCheck = true
		}
		if p.changed {
			sub.Rules = p.refreshed
			sub.LastUpdate = nowSeconds
			anyChanged = true
		}
	}

	if !anyChanged {
		for _, p := range plans {
			delete(a.subscriptionRetries, p.id)
		}
		if firstCheck {
			a.subscriptionSavePending.Store(true)
		}
		a.stateMu.Unlock()
		return false, nil
	}

	if err := a.syncSubscriptionRuleSetsLocked(); err != nil {
		for _, p := range plans {
			a.subscriptionFailed(p.id, p.url, now.Add(time.Since(started)))
		}
		for _, r := range rollback {
			r.sub.Rules = r.rules
			r.sub.LastCheck = r.lastCheck
			r.sub.LastUpdate = r.lastUpdate
		}
		rollbackErr := a.syncSubscriptionRuleSetsLocked()
		a.stateMu.Unlock()
		if rollbackErr != nil {
			return true, errors.Join(err, fmt.Errorf("failed to rollback subscription sync: %w", rollbackErr))
		}
		return true, err
	}
	refresh := rand.Text()
	for _, p := range plans {
		delete(a.subscriptionRetries, p.id)
	}
	for _, r := range rollback {
		if r.changed {
			r.sub.RulesRevision = refresh
		}
	}
	a.subscriptionRevision = app.SubscriptionSettingsRevision(a.subscriptionRevision) + "." + refresh
	a.subscriptionSavePending.Store(true)
	a.stateMu.Unlock()
	return true, nil
}

func findSubscriptionByID(subs []*models.Subscription, id intID.ID) *models.Subscription {
	for _, sub := range subs {
		if sub != nil && sub.ID == id {
			return sub
		}
	}
	return nil
}
