package magitrickle

import (
	"bytes"
	"context"
	"testing"
	"time"

	"magitrickle/app"
	"magitrickle/models"
	"magitrickle/utils/intID"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// captureLog redirects the global logger until the end of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var output bytes.Buffer
	previous := log.Logger
	log.Logger = zerolog.New(&output)
	t.Cleanup(func() { log.Logger = previous })
	return &output
}

// must ends the test, or the subtest whose t it gets, if err is not nil.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// ruleValues copies the rules, so that a comparison with them also notices a
// change in place.
func ruleValues(rules []*models.SubscriptionRule) []models.SubscriptionRule {
	values := make([]models.SubscriptionRule, len(rules))
	for i, rule := range rules {
		values[i] = *rule
	}
	return values
}

func (a *App) ReplaceGroups(groups []*models.Group) error {
	_, r := a.GroupSnapshot()
	_, err := a.ReplaceGroupsIfCurrent(groups, r)
	return err
}
func (a *App) AddSubscription(s *models.Subscription) error {
	_, err := a.AddSubscriptionIfCurrent(s, app.SubscriptionRevision{})
	return err
}
func (a *App) ReplaceSubscriptions(subs []*models.Subscription) error {
	edits := make(map[intID.ID]bool)
	for _, s := range subs {
		if s != nil {
			edits[s.ID] = true
		}
	}
	_, err := a.ReplaceSubscriptionsIfCurrent(subs, app.SubscriptionRevision{Value: a.subscriptionRevision}, edits)
	return err
}

func (a *App) UpdateGroup(model *models.Group) error {
	return a.updateGroup(model, nil)
}

func (a *App) SyncSubscriptionByID(id intID.ID, now time.Time, urlOverride string) (app.SubscriptionSyncResult, bool, error) {
	return a.SyncSubscriptionByIDContext(context.Background(), id, now, urlOverride, app.SubscriptionRevision{})
}

func (a *App) SyncDueSubscriptions(now time.Time) (bool, error) {
	return a.syncDueSubscriptions(context.Background(), now)
}
