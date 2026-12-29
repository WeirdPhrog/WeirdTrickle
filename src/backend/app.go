package magitrickle

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"magitrickle/app"
	"magitrickle/constant"
	groupruntime "magitrickle/groups"
	"magitrickle/internal/interfaces"
	"magitrickle/models"
	"magitrickle/rulesets"
	"magitrickle/utils/dnsMITMProxy"
	"magitrickle/utils/intID"
	"magitrickle/utils/netfilterTools"
	"magitrickle/utils/recordsCache"

	"github.com/rs/zerolog/log"
)

var (
	ErrAlreadyRunning           = errors.New("already running")
	ErrGroupIDConflict          = errors.New("group id conflict")
	ErrRuleIDConflict           = errors.New("rule id conflict")
	ErrConfigUnsupportedVersion = errors.New("config unsupported version")
)

// App – основная структура ядра приложения
type App struct {
	enabled atomic.Bool
	ready   atomic.Bool

	config                              models.AppConfig
	configSnapshot                      atomic.Pointer[models.AppConfig]
	dnsRules                            atomic.Pointer[dnsRuleSnapshot]
	configDNSRules                      []rulesets.Spec // stateMu: pending full-config transaction
	routingRestoresPending              atomic.Bool
	routingOrderPending                 atomic.Bool // the kernel may have the sets of a tier in another order
	droppedRuleSets                     []*RuleSet  // failed additions whose removal has not finished
	configSavePending                   atomic.Bool // the file lacks changes that should be in it
	stateMu                             sync.RWMutex
	groupRevision, subscriptionRevision string // protected by stateMu
	configFileMu                        sync.Mutex
	configLoadErr                       error

	subscriptionSyncMu  sync.Mutex
	subscriptionRetries map[intID.ID]subscriptionRetry
	subscriptionFetch   func(context.Context, string, string) (string, error) // immutable dependency; nil uses the protected HTTP downloader

	dnsMITM              *dnsMITMProxy.DNSMITMProxy
	nfHelper             *netfilterTools.Helper
	recordsCache         *recordsCache.Records
	dnsAnswerMu          sync.Mutex // held while one answer is recorded in recordsCache
	userRuleSets         []*RuleSet
	subscriptionRuleSets []*RuleSet
	dnsOverrider         *netfilterTools.PortRemap
	subscriptions        []*models.Subscription

	firewallRebuilt chan struct{} // netfilter.d hook -> event loop
	firewallDirty   atomic.Bool   // a hook left rules missing; the event loop applies them again
}

// New создаёт новый экземпляр App
func New() *App {
	a := &App{
		config:        constant.DefaultAppConfig,
		groupRevision: rand.Text(), subscriptionRevision: rand.Text(),
		firewallRebuilt: make(chan struct{}, 1),
	}
	a.publishConfigLocked()
	if err := a.loadConfig(cfgFileLocation); err != nil {
		log.Error().Err(err).Msg("failed to load config file")
	}
	return a
}

// Config возвращает конфигурацию
func (a *App) Config() models.AppConfig {
	if config := a.configSnapshot.Load(); config != nil {
		return *config
	}
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.config
}

// The copy and its referenced values are immutable after publication.
func (a *App) publishConfigLocked() {
	config := a.config
	a.configSnapshot.Store(&config)
}

// UserGroups returns only user-defined groups.
func (a *App) UserGroups() []app.RuleSet {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	list := make([]app.RuleSet, len(a.userRuleSets))
	for i, g := range a.userRuleSets {
		list[i] = g
	}
	return list
}

// AddGroup добавляет новую группу
func (a *App) AddGroup(groupModel *models.Group) error {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	return a.addGroupLocked(groupModel)
}

func (a *App) addGroupLocked(groupModel *models.Group) error {
	if err := validateGroups([]*models.Group{groupModel}); err != nil {
		return err
	}
	for _, group := range a.userRuleSets {
		if groupModel.ID == group.IDValue() {
			return ErrGroupIDConflict
		}
	}
	grp, err := a.createRuleSet(groupruntime.BuildRuntimeRuleSet(groupModel))
	if err != nil {
		return err
	}
	a.userRuleSets = append(a.userRuleSets, grp)
	a.publishDNSRulesLocked(nil)
	defer a.publishDNSRulesLocked(nil)

	log.Info().
		Str("id", grp.IDValue().String()).
		Str("name", grp.DisplayName()).
		Msg("added group")

	// если приложение уже запущено – включаем группу и выполняем синхронизацию
	if a.enabled.Load() {
		if err := grp.Enable(); err != nil {
			a.userRuleSets = a.userRuleSets[:len(a.userRuleSets)-1]
			err = errors.Join(fmt.Errorf("failed to enable group: %w", err), a.dropRuleSet(grp), a.orderRuleSets(a.userRuleSets, false))
			a.repairFirewall()
			return err
		}
	}
	a.groupRevision = rand.Text()
	return nil
}

// RemoveGroupByID removes a group by ID.
func (a *App) RemoveGroupByID(id intID.ID) (bool, error) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	remaining := make([]*models.Group, 0, len(a.userRuleSets))
	for _, group := range a.userRuleSets {
		if group.IDValue() != id {
			remaining = append(remaining, group.Model())
		}
	}
	if len(remaining) == len(a.userRuleSets) {
		return false, nil
	}
	if err := a.replaceGroupsLocked(remaining); err != nil {
		return false, err
	}
	return true, nil
}

// WithSubscriptions invokes fn while holding the state read lock so the slice
// passed in is a stable snapshot of the live subscriptions. Callers must treat
// the slice and its elements as read-only and must not retain references past
// the callback.
func (a *App) WithSubscriptions(fn func([]*models.Subscription)) string {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	fn(a.subscriptions)
	return a.subscriptionRevision
}

func (a *App) ReplaceSubscriptionsIfCurrent(subscriptions []*models.Subscription, expected app.SubscriptionRevision, edits map[intID.ID]bool) (string, error) {
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if !expected.Matches(a.subscriptionRevision) {
		return "", app.ErrListChanged
	}
	// A refresh can finish between request conversion and taking the write lock.
	current := make(map[intID.ID]*models.Subscription, len(a.subscriptions))
	for _, s := range a.subscriptions {
		current[s.ID] = s
	}
	for _, s := range subscriptions {
		if s == nil {
			continue
		}
		live := current[s.ID]
		if live == nil {
			s.Generation = rand.Text()
			continue
		}
		s.Generation = live.Generation
		if s.URL == live.URL {
			s.LastCheck = live.LastCheck
		}
		if !edits[s.ID] {
			s.Rules, s.LastUpdate, s.RulesRevision = live.Rules, live.LastUpdate, live.RulesRevision
		} else if s.RulesRevision != live.RulesRevision {
			return "", app.ErrListChanged
		}
	}
	// Keep the request's snapshot stable for the response. Refreshes replace
	// rule slices, but mutate subscription fields under stateMu.
	stored := make([]*models.Subscription, len(subscriptions))
	for i, sub := range subscriptions {
		if sub != nil {
			stored[i] = new(*sub)
			if old := current[sub.ID]; old != nil && old.URL == sub.URL {
				delete(current, sub.ID)
			}
		}
	}
	revision, err := a.setSubscriptionsLocked(stored)
	if err == nil {
		// Only removed feeds and changed URLs remain in current.
		for id := range current {
			delete(a.subscriptionRetries, id)
		}
	}
	return revision, err
}

// Caller holds subscriptionSyncMu and stateMu. next must not share its backing
// array with the current list, so the current list remains a valid rollback.
func (a *App) setSubscriptionsLocked(next []*models.Subscription) (string, error) {
	previous := a.subscriptions
	a.subscriptions = next
	if err := a.syncSubscriptionRuleSetsLocked(); err != nil {
		a.subscriptions = previous
		if rollbackErr := a.syncSubscriptionRuleSetsLocked(); rollbackErr != nil {
			return "", errors.Join(err, fmt.Errorf("failed to rollback subscriptions: %w", rollbackErr))
		}
		return "", err
	}
	a.subscriptionRevision = rand.Text()
	return a.subscriptionRevision, nil
}

// AddSubscriptionIfCurrent adds a new subscription if ID is unique and rebuilds subscription rule sets.
func (a *App) AddSubscriptionIfCurrent(subscription *models.Subscription, expected app.SubscriptionRevision) (string, error) {
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()

	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	if expected.Value != "" && !expected.Matches(a.subscriptionRevision) {
		return "", app.ErrListChanged
	}
	for _, sub := range a.subscriptions {
		if sub.ID == subscription.ID {
			return "", app.ErrSubscriptionConflict
		}
	}
	subscription.Generation = rand.Text()
	return a.setSubscriptionsLocked(append(slices.Clip(a.subscriptions), subscription))
}

// RemoveSubscriptionByID removes a subscription by ID.
func (a *App) RemoveSubscriptionByID(id intID.ID, expected app.SubscriptionRevision) (string, error) {
	a.subscriptionSyncMu.Lock()
	defer a.subscriptionSyncMu.Unlock()

	a.stateMu.Lock()
	defer a.stateMu.Unlock()

	if expected.Value != "" && !expected.Matches(a.subscriptionRevision) {
		return "", app.ErrListChanged
	}
	for idx, sub := range a.subscriptions {
		if sub.ID == id {
			rev, err := a.setSubscriptionsLocked(slices.Delete(slices.Clone(a.subscriptions), idx, idx+1))
			if err == nil {
				delete(a.subscriptionRetries, id)
			}
			return rev, err
		}
	}
	return "", app.ErrSubscriptionNotFound
}

// ListInterfaces возвращает список сетевых интерфейсов, доступных для выбора в UI.
func (a *App) ListInterfaces() ([]models.InterfaceInfo, error) {
	return interfaces.List(a.Config().ShowAllInterfaces)
}

func (a *App) ruleSetSnapshot() []*RuleSet {
	a.stateMu.RLock()
	defer a.stateMu.RUnlock()
	return a.ruleSetSnapshotLocked()
}

func (a *App) ruleSetSnapshotLocked() []*RuleSet {
	list := make([]*RuleSet, 0, len(a.userRuleSets)+len(a.subscriptionRuleSets))
	list = append(list, a.userRuleSets...)
	list = append(list, a.subscriptionRuleSets...)
	return list
}
