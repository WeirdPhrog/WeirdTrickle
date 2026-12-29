package magitrickle

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

func TestRetryFailedSubscriptionWriteWithoutRefetch(t *testing.T) {
	n := 0
	a := &App{config: constant.DefaultAppConfig, subscriptions: []*models.Subscription{
		{ID: intID.ID{1}, Enable: true, URL: "https://example.test", Interval: 86400},
	}, subscriptionFetch: func(context.Context, string, string) (string, error) { n++; return "fresh.example", nil }}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.Mkdir(filename, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1800000000, 0)
	tick := func(offset time.Duration) bool {
		t.Helper()
		changed, err := a.syncDueSubscriptionsTo(context.Background(), now.Add(offset), filename)
		if err != nil {
			t.Fatal(err)
		}
		return changed
	}
	if !tick(0) || !a.configSavePending.Load() {
		t.Fatal("failed save was forgotten")
	}
	if err := os.Remove(filename); err != nil {
		t.Fatal(err)
	}
	a.savePendingConfig(filename)
	if a.configSavePending.Load() || n != 1 {
		t.Fatal("save retry refetched or failed")
	}
	loaded := &App{config: constant.DefaultAppConfig}
	if err := loaded.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if len(loaded.subscriptions) != 1 || len(loaded.subscriptions[0].Rules) != 1 || loaded.subscriptions[0].Rules[0].Rule != "fresh.example" {
		t.Fatal("stale config")
	}
	before, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	a.savePendingConfig(filename)
	tick(time.Minute)
	after, err := os.Stat(filename)
	if err != nil || !os.SameFile(before, after) {
		t.Fatal("rewrote unchanged config")
	}
}
