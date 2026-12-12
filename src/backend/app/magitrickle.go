package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"magitrickle/models"
	"magitrickle/utils/intID"
)

var (
	ErrListChanged          = errors.New("list changed; reload and retry")
	ErrGroupNotFound        = errors.New("group not found")
	ErrGroupChanged         = errors.New("group changed during the request; reload and retry")
	ErrSubscriptionConflict = errors.New("subscription id conflict")
	ErrSubscriptionNotFound = errors.New("subscription not found")
	ErrSubscriptionInvalid  = errors.New("subscription invalid")
	ErrSubscriptionFetch    = errors.New("subscription fetch failed")
)

// Scheduled refreshes replace only the suffix. User edits and reloads
// replace the entire revision, invalidating every outstanding draft.
func SubscriptionSettingsRevision(revision string) string {
	settings, _, _ := strings.Cut(revision, ".")
	return settings
}

// Scoped clients protect rule edits with a separate revision per subscription.
type SubscriptionRevision struct {
	Value  string
	Scoped bool
}

func (r SubscriptionRevision) Matches(current string) bool {
	return r.Value == current || r.Scoped && SubscriptionSettingsRevision(r.Value) == SubscriptionSettingsRevision(current)
}

type SubscriptionSyncResult struct {
	RulesRevision string
	Revision      string
	URL           string
	LastUpdate    uint32
	Rules         []*models.SubscriptionRule
}

// Main is the application surface used by the HTTP and Unix-socket API.
type Main interface {
	Config() models.AppConfig
	RoutingStatus() []models.RoutingRestoreStatus
	UserGroups() []RuleSet
	AddGroup(groupModel *models.Group) error
	UpdateGroupIfCurrent(groupModel, expected *models.Group) error
	GroupSnapshot() ([]*models.Group, string)
	ReplaceGroupsIfCurrent(groups []*models.Group, expected string) (string, error)
	RemoveGroupByID(id intID.ID) (bool, error)
	WithSubscriptions(fn func([]*models.Subscription)) string
	ReplaceSubscriptionsIfCurrent(subscriptions []*models.Subscription, expected SubscriptionRevision, edits map[intID.ID]bool) (string, error)
	AddSubscriptionIfCurrent(subscription *models.Subscription, expected SubscriptionRevision) (string, error)
	RemoveSubscriptionByID(id intID.ID, expected SubscriptionRevision) (string, error)
	SyncSubscriptionByIDContext(ctx context.Context, id intID.ID, now time.Time, urlOverride string, expected SubscriptionRevision) (result SubscriptionSyncResult, changed bool, err error)
	FetchSubscriptionList(ctx context.Context, url string) (string, error)
	SetSubscriptionFetchInterface(name string) error
	ListInterfaces() ([]models.InterfaceInfo, error)
	SaveConfig() error
	ForceCommitIPTables() error
}

// RuleSet is the read-only view of a user group exposed to the API.
type RuleSet interface {
	Model() *models.Group
}
