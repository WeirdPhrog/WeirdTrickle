package magitrickle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magitrickle/api/v1"
	"magitrickle/api/v1/types"
	"magitrickle/app"
	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

func TestEmptyDownloadedSubscriptionRetainsRulesAndBacksOff(t *testing.T) {
	for _, body := range []string{"", " \r\n\t", "# temporarily empty, try later\n"} {
		t.Run(body, func(t *testing.T) {
			var requests atomic.Int32
			var recovered atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if recovered.Load() {
					_, _ = w.Write([]byte("old.example\n"))
				} else {
					_, _ = w.Write([]byte(body))
				}
			}))
			defer server.Close()
			id := intID.ID{1}
			rule := &models.SubscriptionRule{ID: intID.ID{2}, Rule: "old.example", Type: models.RuleTypeDomain, Enable: false}
			sub := &models.Subscription{ID: id, URL: server.URL, Enable: true, Interval: 60, LastCheck: 1, LastUpdate: 1, Rules: []*models.SubscriptionRule{rule}}
			a := &App{subscriptionFetch: fetchSubscriptionFixture, subscriptions: []*models.Subscription{sub}}
			now := time.Unix(1800000000, 0)
			for _, offset := range []time.Duration{0, 75 * time.Second, 2 * time.Minute} {
				if changed, err := a.SyncDueSubscriptions(now.Add(offset)); changed || err != nil {
					t.Fatalf("empty auto-refresh changed routing: %t, %v", changed, err)
				}
			}
			if _, changed, err := a.SyncSubscriptionByID(id, now.Add(2*time.Minute), ""); !errors.Is(err, app.ErrSubscriptionFetch) || changed {
				t.Fatalf("empty manual refresh succeeded: %t, %v", changed, err)
			}
			if requests.Load() != 3 || a.subscriptionRetries[id].delay != 4*time.Minute || len(sub.Rules) != 1 || sub.Rules[0] != rule || sub.LastCheck != 1 || sub.LastUpdate != 1 {
				t.Fatal("empty response lost rules, timestamps, or retry backoff")
			}
			recovered.Store(true)
			if _, _, err := a.SyncSubscriptionByID(id, now.Add(2*time.Minute), ""); err != nil {
				t.Fatal(err)
			}
			if requests.Load() != 4 || len(a.subscriptionRetries) != 0 || sub.Rules[0] != rule {
				t.Fatal("manual recovery did not retain overrides and clear backoff")
			}
		})
	}
}

func TestListSaveDropsRetriesOnlyForDeletedOrReplacedFeeds(t *testing.T) {
	a := &App{subscriptionRevision: "v1"}
	for i, url := range []string{"https://one.test", "https://two.test", "https://three.test"} {
		id := intID.ID{byte(i + 1)}
		a.subscriptions = append(a.subscriptions, &models.Subscription{ID: id, URL: url})
		a.subscriptionFailed(id, url, time.Now())
	}
	next := []*models.Subscription{{ID: intID.ID{2}, URL: "https://two.test"}, {ID: intID.ID{3}, URL: "https://new.test"}}
	if _, err := a.ReplaceSubscriptionsIfCurrent(next, app.SubscriptionRevision{Value: "stale"}, nil); !errors.Is(err, app.ErrListChanged) || len(a.subscriptionRetries) != 3 {
		t.Fatalf("conflict changed retry state: %v, %v", err, a.subscriptionRetries)
	}
	if _, err := a.ReplaceSubscriptionsIfCurrent(next, app.SubscriptionRevision{Value: "v1"}, nil); err != nil {
		t.Fatal(err)
	}
	if len(a.subscriptionRetries) != 1 || a.subscriptionRetries[intID.ID{2}].delay != time.Minute {
		t.Fatalf("wrong retry state: %v", a.subscriptionRetries)
	}
}

// Saving a new URL keeps the old rules until the new source answers, and the
// scheduler must not wait for the interval counted from the old source.
func TestReplacedURLIsRefreshedAtNextTick(t *testing.T) {
	const content = "same.example"
	id := intID.ID{1}
	now := time.Unix(1800000000, 0)
	var fetched []string
	a := &App{
		config: constant.DefaultAppConfig, subscriptionRevision: "v1",
		subscriptions: []*models.Subscription{{ID: id, Enable: true, URL: "https://old.test", Interval: 86400}},
		subscriptionFetch: func(_ context.Context, url, _ string) (string, error) {
			fetched = append(fetched, url)
			return content, nil
		},
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	tick := func() {
		t.Helper()
		now = now.Add(time.Minute)
		if _, err := a.syncDueSubscriptionsTo(t.Context(), now, filename); err != nil {
			t.Fatal(err)
		}
	}
	tick()
	tick()
	if len(fetched) != 1 {
		t.Fatalf("refetched before the interval: %v", fetched)
	}
	edited := *a.subscriptions[0]
	edited.URL, edited.LastCheck, edited.LastUpdate = "https://new.test", 0, 0
	if _, err := a.ReplaceSubscriptionsIfCurrent([]*models.Subscription{&edited}, app.SubscriptionRevision{Value: a.subscriptionRevision}, map[intID.ID]bool{id: true}); err != nil {
		t.Fatal(err)
	}
	if len(a.subscriptions[0].Rules) != 1 {
		t.Fatal("old rules were dropped before the new source answered")
	}
	tick()
	tick()
	if len(fetched) != 2 || fetched[1] != "https://new.test" {
		t.Fatalf("new URL was not fetched once: %v", fetched)
	}
	// The new source returned the same rules. Its time must still be saved, or
	// every restart would fetch it again.
	loaded := &App{config: constant.DefaultAppConfig}
	if err := loaded.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if got := loaded.subscriptions[0]; got.URL != "https://new.test" || got.LastUpdate == 0 || a.configSavePending.Load() {
		t.Fatalf("saved subscription: %+v", got)
	}
}

// With save=false nothing may reach the disk later, on a scheduler tick.
func TestManualSyncLeavesSavingToCaller(t *testing.T) {
	id := intID.ID{1}
	now := time.Unix(1800000000, 0)
	a := &App{
		config:            constant.DefaultAppConfig,
		subscriptions:     []*models.Subscription{{ID: id, Enable: true, URL: "https://old.test"}},
		subscriptionFetch: func(context.Context, string, string) (string, error) { return "same.example", nil },
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	for _, url := range []string{"https://old.test", "https://new.test"} {
		result, changed, err := a.SyncSubscriptionByID(id, now, url)
		if err != nil || !changed || result.LastUpdate == 0 {
			t.Fatalf("%s: changed=%t, %+v, %v", url, changed, result, err)
		}
		if _, err := a.syncDueSubscriptionsTo(t.Context(), now.Add(time.Minute), filename); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: the scheduler saved a manual sync: %v", url, err)
		}
	}
	if _, changed, err := a.SyncSubscriptionByID(id, now, "https://new.test"); err != nil || changed {
		t.Fatalf("nothing new to save: changed=%t, %v", changed, err)
	}
}

func TestSubscriptionFailureBackoffPreservesRulesAndAllowsManualSync(t *testing.T) {
	var requests atomic.Int32
	var success atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if !success.Load() {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("vpn.example\n"))
	}))
	defer server.Close()
	id := intID.ID{1}
	rule := &models.SubscriptionRule{ID: intID.ID{2}, Rule: "vpn.example", Type: models.RuleTypeDomain, Enable: true}
	sub := &models.Subscription{ID: id, URL: server.URL, Enable: true, Interval: 86400, LastUpdate: 1, Rules: []*models.SubscriptionRule{rule}}
	a := &App{subscriptionFetch: fetchSubscriptionFixture, subscriptions: []*models.Subscription{sub}}
	now := time.Unix(1800000000, 0)
	for _, offset := range []time.Duration{0, 75 * time.Second, 2 * time.Minute} {
		if _, err := a.syncDueSubscriptions(context.Background(), now.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("retry was not delayed after repeated failures: %d attempts", requests.Load())
	}
	if sub.Rules[0] != rule || sub.LastUpdate != 1 || sub.LastCheck != 0 {
		t.Fatal("failed download changed the last good subscription")
	}
	success.Store(true)
	if _, _, err := a.SyncSubscriptionByID(id, now.Add(2*time.Minute), ""); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 3 || len(a.subscriptionRetries) != 0 {
		t.Fatal("manual sync did not bypass and reset the retry delay")
	}
}

// Stopping the service cancels an update. The log must not report it as an
// error, and the lists fetched so far must not reach rules that are about to be
// removed, or the config.
func TestStoppedSyncIsNotAFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		last func(context.Context) (string, error)
	}{
		{"during the last download", func(ctx context.Context) (string, error) { return "", ctx.Err() }},
		{"after the last download", func(context.Context) (string, error) { return "new.example", nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := captureLog(t)
			ctx, cancel := context.WithCancel(t.Context())
			first := &models.Subscription{ID: intID.ID{1}, Enable: true, URL: "https://one.test", Interval: 86400}
			second := &models.Subscription{ID: intID.ID{2}, Enable: true, URL: "https://two.test", Interval: 86400}
			a := &App{
				config:        constant.DefaultAppConfig,
				subscriptions: []*models.Subscription{first, second},
				subscriptionFetch: func(ctx context.Context, url, _ string) (string, error) {
					if url == second.URL {
						cancel()
						return tc.last(ctx)
					}
					return "new.example", nil
				},
				configLoadErr: errors.New("test: skip writing configuration"),
			}
			a.StartSubscriptionAutoUpdate(ctx)
			if output.Len() != 0 {
				t.Errorf("logged a cancelled update: %s", output)
			}
			for _, sub := range a.subscriptions {
				if len(sub.Rules) != 0 || sub.LastCheck != 0 || sub.LastUpdate != 0 {
					t.Errorf("a cancelled update changed the subscription: %+v", sub)
				}
			}
			if a.configSavePending.Load() || len(a.subscriptionRetries) != 0 {
				t.Errorf("a cancelled update left work: save=%t, %v", a.configSavePending.Load(), a.subscriptionRetries)
			}
		})
	}
}

func TestReloadDropsRetriesOnlyForDeletedOrReplacedFeeds(t *testing.T) {
	list := func(urls ...string) (subs []*models.Subscription) {
		for i, url := range urls {
			if url != "" {
				subs = append(subs, &models.Subscription{ID: intID.ID{byte(i + 1)}, URL: url})
			}
		}
		return subs
	}
	a := &App{config: constant.DefaultAppConfig, subscriptions: list("https://one.test", "https://two.test", "https://three.test")}
	for _, sub := range a.subscriptions {
		a.subscriptionFailed(sub.ID, sub.URL, time.Now())
	}
	reload := func(subs []*models.Subscription) error {
		filename := filepath.Join(t.TempDir(), "config.yaml")
		if err := (&App{config: constant.DefaultAppConfig, subscriptions: subs}).saveConfig(filename); err != nil {
			t.Fatal(err)
		}
		return a.loadConfig(filename)
	}
	// A refused configuration removes nothing.
	invalid := []*models.Subscription{{ID: intID.ID{9}, Rules: []*models.SubscriptionRule{{Type: "unknown", Enable: true}}}}
	if err := reload(invalid); err == nil || len(a.subscriptionRetries) != 3 {
		t.Fatalf("a failed reload: %v, retries %v", err, a.subscriptionRetries)
	}
	if err := reload(list("", "https://two.test", "https://new.test")); err != nil {
		t.Fatal(err)
	}
	if len(a.subscriptionRetries) != 1 || a.subscriptionRetries[intID.ID{2}].url != "https://two.test" {
		t.Fatalf("retries after the reload: %v", a.subscriptionRetries)
	}
}

func TestSubscriptionBackoffIsBoundedAndDoesNotDelayChangedURL(t *testing.T) {
	a := &App{}
	id := intID.ID{1}
	now := time.Unix(1800000000, 0)
	for i := 0; i < 20; i++ {
		a.subscriptionFailed(id, "http://old.example", now)
	}
	if retry := a.subscriptionRetries[id]; retry.delay != 15*time.Minute || !retry.next.Equal(now.Add(15*time.Minute)) {
		t.Fatalf("unbounded backoff: %+v", retry)
	}
	a.subscriptionFailed(id, "http://new.example", now)
	if a.subscriptionRetries[id].delay != time.Minute {
		t.Fatal("a different URL inherited the old failure delay")
	}
}

func TestSubscriptionApplyFailureBackoffAndManualRecovery(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("new.example\n"))
	}))
	defer server.Close()
	id := intID.ID{1}
	oldRules := []*models.SubscriptionRule{{ID: intID.ID{2}, Rule: "old.example", Type: models.RuleTypeDomain, Enable: true}}
	// Duplicate runtime IDs cause a deterministic apply failure without kernel
	// privileges. Successful HTTP downloads must not reset the apply backoff.
	a := &App{subscriptionFetch: fetchSubscriptionFixture, subscriptions: []*models.Subscription{
		{ID: id, URL: server.URL, Enable: true, Interval: 60, Rules: oldRules},
		{ID: id, URL: server.URL, Enable: true, Interval: 0, Rules: oldRules},
	}, configLoadErr: errors.New("test: skip writing configuration")}
	now := time.Unix(1800000000, 0)
	for _, offset := range []time.Duration{0, 75 * time.Second} {
		if _, err := a.SyncDueSubscriptions(now.Add(offset)); err == nil {
			t.Fatal("expected subscription apply failure")
		}
	}
	if _, err := a.SyncDueSubscriptions(now.Add(2 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 || a.subscriptionRetries[id].delay != 2*time.Minute {
		t.Fatalf("apply failures kept fetching every minute: %d requests, retry=%+v", requests.Load(), a.subscriptionRetries[id])
	}
	if a.subscriptions[0].Rules[0] != oldRules[0] || a.subscriptions[0].LastCheck != 0 || a.subscriptions[0].RulesRevision != "" || a.subscriptionRevision != "" {
		t.Fatal("failed apply changed the last good subscription")
	}
	if _, _, err := a.SyncSubscriptionByID(id, now.Add(2*time.Minute), ""); err == nil {
		t.Fatal("manual apply unexpectedly succeeded")
	}
	if requests.Load() != 3 || a.subscriptionRetries[id].delay != 4*time.Minute {
		t.Fatal("a failed manual apply reset the retry delay")
	}
	a.subscriptions = a.subscriptions[:1]
	if _, _, err := a.SyncSubscriptionByID(id, now.Add(2*time.Minute), ""); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 4 || len(a.subscriptionRetries) != 0 || a.subscriptions[0].Rules[0].Rule != "new.example" {
		t.Fatal("manual recovery did not bypass and reset the apply backoff")
	}
}

// A rolled back update has nothing to save. Writing anyway would wear the flash
// and store edits that another request made with save=false.
func TestFailedFirstRefreshDoesNotSaveConfig(t *testing.T) {
	// Duplicate runtime IDs make applying the rules fail.
	sub := func(interval uint32) *models.Subscription {
		return &models.Subscription{ID: intID.ID{1}, Enable: true, URL: "https://one.test", Interval: interval}
	}
	a := &App{
		config:            constant.DefaultAppConfig,
		subscriptions:     []*models.Subscription{sub(86400), sub(0)},
		subscriptionFetch: func(context.Context, string, string) (string, error) { return "new.example", nil },
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	now := time.Unix(1800000000, 0)
	if _, err := a.syncDueSubscriptionsTo(t.Context(), now, filename); err == nil {
		t.Fatal("expected an apply failure")
	}
	if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) || a.configSavePending.Load() {
		t.Fatalf("a rolled back update was saved: %v, pending=%t", err, a.configSavePending.Load())
	}
	// The next attempt succeeds and must be saved.
	a.subscriptions = a.subscriptions[:1]
	if _, err := a.syncDueSubscriptionsTo(t.Context(), now.Add(time.Hour), filename); err != nil {
		t.Fatal(err)
	}
	loaded := &App{config: constant.DefaultAppConfig}
	if err := loaded.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if got := loaded.subscriptions[0]; got.LastUpdate == 0 || len(got.Rules) != 1 {
		t.Fatalf("saved subscription: %+v", got)
	}
}

func TestUnsupportedDownloadedRuleRetainsRulesAndBacksOff(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("not a supported rule"))
	}))
	defer server.Close()
	id := intID.ID{1}
	rules := []*models.SubscriptionRule{{ID: intID.ID{2}, Rule: "old.example", Type: models.RuleTypeDomain, Enable: true}}
	a := &App{subscriptionFetch: fetchSubscriptionFixture, subscriptions: []*models.Subscription{{ID: id, URL: server.URL, Enable: true, Interval: 60, Rules: rules}}}
	now := time.Unix(1800000000, 0)
	for _, offset := range []time.Duration{0, 75 * time.Second, 2 * time.Minute} {
		if _, err := a.SyncDueSubscriptions(now.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	if requests.Load() != 2 || a.subscriptions[0].Rules[0] != rules[0] || a.subscriptions[0].LastUpdate != 0 {
		t.Fatal("an unsupported downloaded rule was published or retried without backoff")
	}
}

func TestSyncSubscriptionByIDUsesOverrideURLAndPersistsURL(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/old":
			_, _ = w.Write([]byte("old.example.com\n"))
		case "/new":
			_, _ = w.Write([]byte("new.example.com\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	subID := intID.ID{0xa1, 0xb2, 0xc3, 0xd4}
	app := &App{
		subscriptionFetch: fetchSubscriptionFixture,
		subscriptions: []*models.Subscription{
			{
				ID:     subID,
				Enable: true,
				URL:    server.URL + "/old",
				Rules: []*models.SubscriptionRule{
					{
						ID:     intID.ID{0x11, 0x22, 0x33, 0x44},
						Rule:   "old.example.com",
						Type:   models.RuleTypeDomain,
						Enable: true,
					},
				},
			},
		},
	}

	updated, changed, err := app.SyncSubscriptionByID(subID, time.Unix(1800000000, 0), server.URL+"/new")
	if err != nil {
		t.Fatalf("SyncSubscriptionByID returned error: %v", err)
	}
	if !changed {
		t.Fatal("SyncSubscriptionByID changed = false, want true")
	}
	if updated.URL != server.URL+"/new" {
		t.Fatalf("updated URL = %q, want %q", updated.URL, server.URL+"/new")
	}
	if len(updated.Rules) != 1 || updated.Rules[0].Rule != "new.example.com" {
		t.Fatalf("updated rules = %#v, want new.example.com", updated.Rules)
	}

	app.WithSubscriptions(func(snapshot []*models.Subscription) {
		if len(snapshot) != 1 {
			t.Fatalf("stored subscriptions = %d, want 1", len(snapshot))
		}
		if snapshot[0].URL != server.URL+"/new" {
			t.Fatalf("stored URL = %q, want %q", snapshot[0].URL, server.URL+"/new")
		}
		if len(snapshot[0].Rules) != 1 || snapshot[0].Rules[0].Rule != "new.example.com" {
			t.Fatalf("stored rules = %#v, want new.example.com", snapshot[0].Rules)
		}
	})
}

func TestAutoRefreshPublishesRevisionWithRules(t *testing.T) {
	sub := &models.Subscription{ID: intID.ID{1}, Enable: true, URL: "https://example.test", Interval: 60}
	a := &App{subscriptionRevision: "initial", subscriptions: []*models.Subscription{sub},
		subscriptionFetch: func(context.Context, string, string) (string, error) { return "fresh.example", nil },
		configLoadErr:     errors.New("test: skip writing configuration")}
	now := time.Unix(1800000000, 0)
	// Hold the save lock so the new list is readable before persistence.
	a.configFileMu.Lock()
	done := make(chan error, 1)
	go func() { _, err := a.SyncDueSubscriptions(now); done <- err }()
	var revision string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		ready := false
		revision = a.WithSubscriptions(func(subs []*models.Subscription) { ready = len(subs[0].Rules) == 1 })
		if ready {
			break
		}
		time.Sleep(time.Millisecond)
	}
	a.configFileMu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if revision == "" || revision == "initial" {
		t.Fatal("new rules became visible under old revision")
	}
	if _, err := a.ReplaceSubscriptionsIfCurrent([]*models.Subscription{{ID: sub.ID}}, app.SubscriptionRevision{Value: "initial", Scoped: true}, map[intID.ID]bool{sub.ID: true}); !errors.Is(err, app.ErrListChanged) {
		t.Fatalf("stale edit: %v", err)
	}
	if changed, err := a.SyncDueSubscriptions(now.Add(time.Minute)); err != nil || changed || a.subscriptionRevision != revision {
		t.Fatal("unchanged feed should not invalidate edits")
	}
}

func TestAutoRefreshConflictsOnlyWithAffectedRules(t *testing.T) {
	const draft = `{"subscriptions":[{"id":"01000000","name":"A","url":"https://a.example","rulesRevision":""},{"id":"02000000","name":"renamed","url":"https://b.example","rulesRevision":""}]}`
	now := time.Unix(1800000000, 0)
	newApp := func(t *testing.T) *App {
		t.Helper()
		a := &App{subscriptionRevision: "initial", subscriptions: []*models.Subscription{
			{ID: intID.ID{1}, Enable: true, Interval: 60, URL: "https://a.example"},
			{ID: intID.ID{2}, Enable: true, URL: "https://b.example"},
		}, subscriptionFetch: func(context.Context, string, string) (string, error) { return "fresh.example", nil },
			configLoadErr: errors.New("test: skip writing configuration")}
		if changed, err := a.SyncDueSubscriptions(now); err != nil || !changed {
			t.Fatalf("refresh: %t, %v", changed, err)
		}
		return a
	}
	send := func(t *testing.T, a *App, method, path, revision, body string, status int) string {
		t.Helper()
		w := httptest.NewRecorder()
		v1.NewRouter(a).ServeHTTP(w, httptest.NewRequest(method, "/subscriptions"+path+"?save=false&revision="+revision, strings.NewReader(body)))
		if w.Code != status {
			t.Fatalf("%s %s: got %d, want %d: %s", method, path, w.Code, status, w.Body.String())
		}
		return w.Body.String()
	}

	empty := newApp(t)
	send(t, empty, "PUT", "", "initial", `{"subscriptions":[]}`, 409)
	if len(empty.subscriptions) != 2 {
		t.Fatal("stale bulk deletion changed the active list")
	}
	send(t, empty, "PUT", "", empty.subscriptionRevision, `{"subscriptions":[]}`, 200)
	if len(empty.subscriptions) != 0 {
		t.Fatal("saving an empty list did not delete all subscriptions")
	}

	a := newApp(t)
	stale := strings.Replace(draft, `"name":"A"`, `"rules":[]`, 1)
	send(t, a, "PUT", "", "initial", stale, 409)
	send(t, a, "PUT", "", "initial", strings.Replace(draft, "a.example", "new.example", 1), 409)
	send(t, a, "PUT", "", "initial", strings.Replace(draft, `"name":"A"`, `"lastUpdate":1`, 1), 409)
	send(t, a, "PUT", "", "initial", strings.ReplaceAll(stale, `,"rulesRevision":""`, ""), 409)
	send(t, a, "PUT", "", "initial", strings.Replace(draft, `,"rulesRevision":""`, "", 1), 409)
	body := send(t, a, "PUT", "", "initial", draft, 200)
	var saved types.SubscriptionsSavedRes
	if err := json.Unmarshal([]byte(body), &saved); err != nil {
		t.Fatal(err)
	}
	updated := saved.Updated[0]
	if len(saved.Updated) != 1 || updated.Rules == nil || len(*updated.Rules) != 1 || (*updated.Rules)[0].Rule != "fresh.example" || updated.RulesRevision != a.subscriptions[0].RulesRevision || updated.LastUpdate != uint32(now.Unix()) {
		t.Fatalf("expected only the refreshed subscription in response: %s", body)
	}
	first := a.subscriptions[0]
	if a.subscriptions[1].Name != "renamed" || len(first.Rules) != 1 || first.Rules[0].Rule != "fresh.example" || first.LastUpdate != uint32(now.Unix()) || first.LastCheck != first.LastUpdate {
		t.Fatalf("lost edit or automatic refresh: %#v", first)
	}
	// The draft still has A's old rules, even after saving B successfully.
	send(t, a, "PUT", "", a.subscriptionRevision, stale, 409)
	send(t, a, "PUT", "", "initial", draft, 409)
	send(t, a, "DELETE", "/02000000", "initial", "", 409)
	fresh := send(t, a, "GET", "", "", "", 200)
	if first.RulesRevision == "" || !strings.Contains(fresh, first.RulesRevision) {
		t.Fatalf("missing rules revision: %s", fresh)
	}
	send(t, a, "PUT", "", a.subscriptionRevision, strings.Replace(stale, `"rulesRevision":""`, `"rulesRevision":"`+first.RulesRevision+`"`, 1), 200)
	if len(a.subscriptions[0].Rules) != 0 {
		t.Fatal("fresh rules edit was ignored")
	}

	send(t, newApp(t), "PUT", "", "initial", strings.Replace(draft, `"name":"renamed"`, `"rules":[{"rule":"b.example","type":"domain","enable":true}]`, 1), 200)
	legacy := newApp(t)
	send(t, legacy, "PUT", "", legacy.subscriptionRevision, strings.ReplaceAll(stale, `,"rulesRevision":""`, ""), 200)
	for _, action := range []struct{ method, path, body string }{
		{"DELETE", "/02000000", ""},
		{"POST", "/02000000/sync", "{}"},
		{"POST", "", `{"name":"C","url":"https://c.example"}`},
	} {
		send(t, newApp(t), action.method, action.path, "initial", action.body, 409)
		send(t, newApp(t), action.method, action.path, "initial&scoped=true", action.body, 200)
	}
}

func TestRefreshBetweenSubscriptionReadAndWrite(t *testing.T) {
	live := &models.Subscription{ID: intID.ID{1}, URL: "https://a.example", RulesRevision: "fresh", LastCheck: 2, LastUpdate: 2,
		Rules: []*models.SubscriptionRule{{Rule: "fresh.example", Type: "domain", Enable: true}}}
	a := &App{subscriptionRevision: "initial.fresh", subscriptions: []*models.Subscription{live}}
	draft := &models.Subscription{ID: live.ID, URL: live.URL, Name: "renamed"}
	expected := app.SubscriptionRevision{Value: "initial"}
	if _, err := a.ReplaceSubscriptionsIfCurrent([]*models.Subscription{draft}, expected, nil); !errors.Is(err, app.ErrListChanged) {
		t.Fatalf("legacy write lost the concurrent refresh: %v", err)
	}
	expected.Scoped = true
	if _, err := a.ReplaceSubscriptionsIfCurrent([]*models.Subscription{draft}, expected, nil); err != nil {
		t.Fatal(err)
	}
	if draft.RulesRevision != "fresh" || draft.LastCheck != 2 || draft.LastUpdate != 2 || len(draft.Rules) != 1 || draft.Rules[0] != live.Rules[0] {
		t.Fatalf("lost concurrent update: %#v", draft)
	}
}

func TestLegacyMetadataSaveDoesNotAuthorizeStaleRules(t *testing.T) {
	a := &App{subscriptionRevision: "initial", subscriptions: []*models.Subscription{
		{ID: intID.ID{1}, Name: "A", Enable: true, Interval: 60, URL: "https://a.example",
			Rules: []*models.SubscriptionRule{{ID: intID.ID{3}, Type: "namespace", Rule: "old.example", Enable: true}}},
		{ID: intID.ID{2}, Name: "B", Enable: true, URL: "https://b.example"},
	}, subscriptionFetch: func(context.Context, string, string) (string, error) { return "fresh.example", nil },
		configLoadErr: errors.New("test: skip writing configuration")}
	if changed, err := a.SyncDueSubscriptions(time.Unix(1800000000, 0)); err != nil || !changed {
		t.Fatalf("refresh: changed=%t, err=%v", changed, err)
	}
	put := func(revision, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		v1.NewRouter(a).ServeHTTP(w, httptest.NewRequest("PUT", "/subscriptions?save=false&revision="+revision, strings.NewReader(body)))
		return w
	}
	const draft = `{"subscriptions":[{"id":"01000000","name":"A","url":"https://a.example"},{"id":"02000000","name":"renamed","url":"https://b.example"}]}`
	w := put("initial", draft)
	if w.Code == http.StatusConflict {
		return
	}
	var saved struct{ Revision string }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &saved) != nil || saved.Revision == "" {
		t.Fatalf("unexpected metadata response: %d %s", w.Code, w.Body.String())
	}
	stale := strings.Replace(draft, `"name":"A"`, `"name":"A","rules":[{"id":"03000000","rule":"old.example","type":"namespace","enable":false}]`, 1)
	w = put(saved.Revision, stale)
	if w.Code != http.StatusConflict || len(a.subscriptions[0].Rules) != 1 || a.subscriptions[0].Rules[0].Rule != "fresh.example" {
		t.Fatalf("metadata-only save enabled stale write: %d %s", w.Code, w.Body.String())
	}
}

func TestSubscriptionSaveReturnsOnlyCanonicalChanges(t *testing.T) {
	a := &App{subscriptionRevision: "current", subscriptions: []*models.Subscription{{ID: intID.ID{1}, URL: "https://a.example", Rules: []*models.SubscriptionRule{{ID: intID.ID{3}, Rule: "big-list.example", Type: "domain", Enable: true}}}}}
	put := func(body string) types.SubscriptionsSavedRes {
		t.Helper()
		w := httptest.NewRecorder()
		v1.NewRouter(a).ServeHTTP(w, httptest.NewRequest("PUT", "/subscriptions?save=false&revision="+a.subscriptionRevision, strings.NewReader(body)))
		var result types.SubscriptionsSavedRes
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.Revision != a.subscriptionRevision {
			t.Fatalf("unexpected save response: %d %s", w.Code, w.Body.String())
		}
		return result
	}
	metadata := put(`{"subscriptions":[{"id":"01000000","name":"renamed","url":"https://a.example","rulesRevision":""}]}`)
	if len(metadata.Updated) != 0 {
		t.Fatal("unchanged list returned on rename")
	}
	edited := put(`{"subscriptions":[{"id":"01000000","name":"renamed","url":"https://a.example","rulesRevision":"","rules":[{"rule":"a.example","type":"domain","enable":true}]}]}`)
	rules := edited.Updated[0].Rules
	if rules == nil || len(*rules) != 1 || (*rules)[0].ID.IsZero() || (*rules)[0].ID != a.subscriptions[0].Rules[0].ID {
		t.Fatal("missing server-assigned rule ID")
	}
}
