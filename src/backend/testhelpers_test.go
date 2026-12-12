package magitrickle

import (
	"context"
	"time"

	"magitrickle/app"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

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
