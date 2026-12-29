package magitrickle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"magitrickle/app"
	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

// slowDownload answers only when the test says so, like a server behind a VPN
// that is down. The channel started reports that a download is running.
type slowDownload struct {
	started chan struct{}
	finish  chan error
}

func newSlowDownload() *slowDownload {
	return &slowDownload{started: make(chan struct{}), finish: make(chan error)}
}

func (d *slowDownload) fetch(context.Context, string, string) (string, error) {
	d.started <- struct{}{}
	return "downloaded.example", <-d.finish
}

func downloadTestApp(d *slowDownload) *App {
	rule := func(id byte, name string) *models.SubscriptionRule {
		return &models.SubscriptionRule{ID: intID.ID{id}, Rule: name, Type: models.RuleTypeDomain, Enable: true}
	}
	return &App{
		config: constant.DefaultAppConfig, subscriptionRevision: "v1", subscriptionFetch: d.fetch,
		subscriptions: []*models.Subscription{
			{ID: intID.ID{1}, Enable: true, URL: "https://one.test", Interval: 60, Rules: []*models.SubscriptionRule{rule(11, "old.example")}},
			{ID: intID.ID{2}, Enable: true, URL: "https://two.test", Rules: []*models.SubscriptionRule{rule(12, "two.example")}},
		},
	}
}

// within fails instead of hanging when edit waits for the download.
func within(t *testing.T, what string, edit func() error) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- edit() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("%s waited for a download", what)
	}
}

func editSubscription(a *App, id byte, edit func(*models.Subscription)) error {
	var next []*models.Subscription
	a.WithSubscriptions(func(subs []*models.Subscription) {
		for _, sub := range subs {
			changed := *sub
			if sub.ID == (intID.ID{id}) {
				edit(&changed)
			}
			next = append(next, &changed)
		}
	})
	return a.ReplaceSubscriptions(next)
}

func TestSubscriptionsCanBeEditedDuringDownloads(t *testing.T) {
	now := time.Unix(1800000000, 0)
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := downloadTestApp(nil).saveConfig(config); err != nil {
		t.Fatal(err)
	}
	for name, download := range map[string]func(*App) error{
		"scheduled": func(a *App) error {
			_, err := a.syncDueSubscriptionsTo(context.Background(), now, filepath.Join(t.TempDir(), "config.yaml"))
			return err
		},
		"manual": func(a *App) error {
			_, _, err := a.SyncSubscriptionByID(intID.ID{1}, now, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newSlowDownload()
			a := downloadTestApp(d)
			result := make(chan error, 1)
			go func() { result <- download(a) }()
			<-d.started
			within(t, "rename", func() error {
				return editSubscription(a, 1, func(sub *models.Subscription) { sub.Name = "renamed" })
			})
			within(t, "add", func() error {
				return a.AddSubscription(&models.Subscription{ID: intID.ID{3}, URL: "https://three.test"})
			})
			within(t, "remove", func() error {
				_, err := a.RemoveSubscriptionByID(intID.ID{2}, app.SubscriptionRevision{})
				return err
			})
			d.finish <- nil
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			if len(a.subscriptions) != 2 || a.subscriptions[0].Name != "renamed" || a.subscriptions[1].ID != (intID.ID{3}) {
				t.Fatalf("the download undid an edit: %+v", a.subscriptions)
			}
			if rules := a.subscriptions[0].Rules; len(rules) != 1 || rules[0].Rule != "downloaded.example" {
				t.Fatalf("the downloaded list was lost: %+v", rules)
			}

			a = downloadTestApp(d)
			go func() { result <- download(a) }()
			<-d.started
			within(t, "reload", func() error { return a.loadConfig(config) })
			d.finish <- nil
			<-result
		})
	}
}

// The scheduler must drop a list that no longer belongs to the subscription.
func TestScheduledDownloadDoesNotOverwriteNewerState(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name string
		edit func(*App) error
		want string // rule after the download
	}{
		{"removed", func(a *App) error {
			_, err := a.RemoveSubscriptionByID(intID.ID{1}, app.SubscriptionRevision{})
			return err
		}, ""},
		{"new URL", func(a *App) error {
			return editSubscription(a, 1, func(sub *models.Subscription) { sub.URL = "https://new.test" })
		}, "old.example"},
		{"disabled", func(a *App) error {
			return editSubscription(a, 1, func(sub *models.Subscription) { sub.Enable = false })
		}, "old.example"},
		{"synced by hand", func(a *App) error {
			a.subscriptions[0].LastCheck = uint32(now.Unix()) + 5
			a.subscriptions[0].Rules = []*models.SubscriptionRule{{ID: intID.ID{13}, Rule: "manual.example", Type: models.RuleTypeDomain}}
			return nil
		}, "manual.example"},
	} {
		for _, failure := range []error{nil, errors.New("no answer")} {
			t.Run(tc.name, func(t *testing.T) {
				d := newSlowDownload()
				a := downloadTestApp(d)
				type outcome struct {
					changed bool
					err     error
				}
				result := make(chan outcome, 1)
				filename := filepath.Join(t.TempDir(), "config.yaml")
				go func() {
					changed, err := a.syncDueSubscriptionsTo(context.Background(), now, filename)
					result <- outcome{changed, err}
				}()
				<-d.started
				within(t, tc.name, func() error { return tc.edit(a) })
				d.finish <- failure
				if got := <-result; got.changed || got.err != nil {
					t.Fatalf("applied a stale list: %+v", got)
				}
				got := ""
				if sub := findSubscriptionByID(a.subscriptions, intID.ID{1}); sub != nil {
					got = sub.Rules[0].Rule
				}
				if got != tc.want || len(a.subscriptionRetries) != 0 {
					t.Fatalf("rule %q, want %q; retries %v", got, tc.want, a.subscriptionRetries)
				}
				if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("saved the config without a change: %v", err)
				}
			})
		}
	}
}

// With an interval of a second the time of the manual sync does not tell that
// it has finished after the scheduled one started.
func TestLateScheduledSyncKeepsManuallySyncedRules(t *testing.T) {
	now := time.Unix(1800000000, 0)
	a := downloadTestApp(nil)
	a.subscriptions[0].Interval = 1
	var requests int
	a.subscriptionFetch = func(context.Context, string, string) (string, error) {
		if requests++; requests > 1 {
			return "old.example", nil
		}
		if _, _, err := a.SyncSubscriptionByID(intID.ID{1}, now.Add(-time.Second), ""); err != nil {
			t.Error(err)
		}
		return "late.example", nil
	}
	if _, err := a.syncDueSubscriptionsTo(context.Background(), now, filepath.Join(t.TempDir(), "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if rule := a.subscriptions[0].Rules[0].Rule; rule != "old.example" {
		t.Fatalf("the late list replaced the synced rules: %q", rule)
	}
}

// A subscription created again with the same ID and URL is another one. The
// list requested for the removed one must not replace its rules.
func TestLateListDoesNotReachRecreatedSubscription(t *testing.T) {
	now := time.Unix(1800000000, 0)
	recreated := func() *models.Subscription {
		return &models.Subscription{ID: intID.ID{1}, Enable: true, URL: "https://one.test", Interval: 60, Rules: []*models.SubscriptionRule{
			{ID: intID.ID{15}, Rule: "recreated.example", Type: models.RuleTypeDomain, Enable: true},
		}}
	}
	config := filepath.Join(t.TempDir(), "config.yaml")
	if err := (&App{config: constant.DefaultAppConfig, subscriptions: []*models.Subscription{recreated()}}).saveConfig(config); err != nil {
		t.Fatal(err)
	}
	remove := func(a *App) error {
		_, err := a.RemoveSubscriptionByID(intID.ID{1}, app.SubscriptionRevision{})
		return err
	}
	for name, recreate := range map[string]func(*App) error{
		"added": func(a *App) error { return errors.Join(remove(a), a.AddSubscription(recreated())) },
		"replaced": func(a *App) error {
			return errors.Join(remove(a), a.ReplaceSubscriptions([]*models.Subscription{recreated()}))
		},
		"reloaded": func(a *App) error { return errors.Join(remove(a), a.loadConfig(config)) },
	} {
		for _, scheduled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, scheduled=%t", name, scheduled), func(t *testing.T) {
				d := newSlowDownload()
				a := downloadTestApp(d)
				result := make(chan error, 1)
				want := app.ErrListChanged
				if scheduled {
					want = nil
				}
				go func() {
					var err error
					if scheduled {
						_, err = a.syncDueSubscriptionsTo(context.Background(), now, filepath.Join(t.TempDir(), "config.yaml"))
					} else {
						_, _, err = a.SyncSubscriptionByID(intID.ID{1}, now, "")
					}
					result <- err
				}()
				<-d.started
				within(t, name, func() error { return recreate(a) })
				d.finish <- nil
				if err := <-result; !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				if sub := findSubscriptionByID(a.subscriptions, intID.ID{1}); sub.Rules[0].Rule != "recreated.example" || sub.LastCheck != 0 {
					t.Fatalf("the late list reached the new subscription: %q, checked %d", sub.Rules[0].Rule, sub.LastCheck)
				}
			})
		}
	}
}

// Rules switched off during the download stay off when the list is applied.
func TestDownloadKeepsRuleEditsMadeMeanwhile(t *testing.T) {
	now := time.Unix(1800000000, 0)
	d := newSlowDownload()
	for name, download := range map[string]func(*App) error{
		"scheduled": func(a *App) error {
			_, err := a.syncDueSubscriptionsTo(context.Background(), now, filepath.Join(t.TempDir(), "config.yaml"))
			return err
		},
		"manual": func(a *App) error {
			_, _, err := a.SyncSubscriptionByID(intID.ID{1}, now, "")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := downloadTestApp(d)
			result := make(chan error, 1)
			go func() { result <- download(a) }()
			<-d.started
			within(t, "rule edit", func() error {
				return editSubscription(a, 1, func(sub *models.Subscription) {
					sub.Rules = []*models.SubscriptionRule{{ID: intID.ID{14}, Rule: "downloaded.example", Type: models.RuleTypeDomain, Enable: false}}
				})
			})
			d.finish <- nil
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			rules := a.subscriptions[0].Rules
			if len(rules) != 1 || rules[0].ID != (intID.ID{14}) || rules[0].Enable {
				t.Fatalf("the download switched the rule back on: %+v", rules[0])
			}
		})
	}
}

// The panel sends the revision it has read. If the list was edited elsewhere
// during a manual sync, answering with a fresh revision would let the panel
// overwrite that edit.
func TestManualSyncReportsEditsMadeDuringDownload(t *testing.T) {
	now := time.Unix(1800000000, 0)
	renameOther := func(a *App) error {
		return editSubscription(a, 2, func(sub *models.Subscription) { sub.Name = "renamed" })
	}
	changeURL := func(a *App) error {
		return editSubscription(a, 1, func(sub *models.Subscription) { sub.URL = "https://new.test" })
	}
	remove := func(a *App) error {
		_, err := a.RemoveSubscriptionByID(intID.ID{1}, app.SubscriptionRevision{})
		return err
	}
	scheduled := func(a *App) error {
		a.stateMu.Lock()
		defer a.stateMu.Unlock()
		a.subscriptionRevision += ".refresh"
		return nil
	}
	for _, tc := range []struct {
		name     string
		revision app.SubscriptionRevision
		url      string
		edit     func(*App) error
		want     error
	}{
		{"edit", app.SubscriptionRevision{Value: "v1", Scoped: true}, "", renameOther, app.ErrListChanged},
		{"scheduled refresh", app.SubscriptionRevision{Value: "v1", Scoped: true}, "", scheduled, nil},
		{"edit, no revision", app.SubscriptionRevision{}, "", renameOther, nil},
		{"new URL, no revision", app.SubscriptionRevision{}, "", changeURL, app.ErrListChanged},
		{"new URL, URL requested", app.SubscriptionRevision{}, "https://requested.test", changeURL, nil},
		{"removed", app.SubscriptionRevision{}, "", remove, app.ErrSubscriptionNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newSlowDownload()
			a := downloadTestApp(d)
			result := make(chan error, 1)
			go func() {
				_, _, err := a.SyncSubscriptionByIDContext(context.Background(), intID.ID{1}, now, tc.url, tc.revision)
				result <- err
			}()
			<-d.started
			within(t, tc.name, func() error { return tc.edit(a) })
			d.finish <- nil
			if err := <-result; !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if sub := findSubscriptionByID(a.subscriptions, intID.ID{1}); sub != nil {
				if applied := sub.Rules[0].Rule == "downloaded.example"; applied != (tc.want == nil) {
					t.Fatalf("applied=%t: %+v", applied, sub)
				}
			}
		})
	}
}

// A manual sync that started first may be answered last. Its list is older
// than the rules another sync has applied meanwhile.
func TestLateManualSyncKeepsFresherRules(t *testing.T) {
	now := time.Unix(1800000000, 0)
	scheduled := func(a *App, later time.Time) error {
		_, err := a.syncDueSubscriptionsTo(context.Background(), later, filepath.Join(t.TempDir(), "config.yaml"))
		return err
	}
	scoped := app.SubscriptionRevision{Value: "v1", Scoped: true}
	for _, tc := range []struct {
		name     string
		id       byte // synced by hand; only subscription 1 is due
		revision app.SubscriptionRevision
		refresh  func(*App, time.Time) error
		want     error
	}{
		{"scheduled refresh", 1, scoped, scheduled, app.ErrListChanged},
		{"scheduled refresh, no revision", 1, app.SubscriptionRevision{}, scheduled, app.ErrListChanged},
		{"scheduled refresh of another subscription", 2, scoped, scheduled, nil},
		{"manual sync, no revision", 1, app.SubscriptionRevision{}, func(a *App, later time.Time) error {
			_, _, err := a.SyncSubscriptionByID(intID.ID{1}, later, "")
			return err
		}, app.ErrListChanged},
	} {
		// The fresher list may match the stored rules, so nothing changes, and
		// may arrive within the same second.
		for fresh, gap := range map[string]time.Duration{"fresh.example": 5 * time.Second, "old.example": 200 * time.Millisecond} {
			t.Run(tc.name+", "+fresh, func(t *testing.T) {
				later := now.Add(gap)
				var requests atomic.Int32
				started, finish := make(chan struct{}), make(chan struct{})
				a := downloadTestApp(nil)
				a.subscriptionFetch = func(context.Context, string, string) (string, error) {
					if requests.Add(1) > 1 {
						return fresh, nil
					}
					close(started)
					<-finish
					return "late.example", nil
				}
				result := make(chan error, 1)
				go func() {
					_, _, err := a.SyncSubscriptionByIDContext(context.Background(), intID.ID{tc.id}, now, "", tc.revision)
					result <- err
				}()
				<-started
				within(t, tc.name, func() error { return tc.refresh(a, later) })
				close(finish)
				if err := <-result; !errors.Is(err, tc.want) {
					t.Fatalf("got %v, want %v", err, tc.want)
				}
				sub := a.subscriptions[0]
				if sub.Rules[0].Rule != fresh || sub.LastUpdate != uint32(later.Unix()) {
					t.Fatalf("the late list replaced the fresher rules: %q, updated %d", sub.Rules[0].Rule, sub.LastUpdate)
				}
				if tc.want == nil && a.subscriptions[1].Rules[0].Rule != "late.example" {
					t.Fatalf("the refresh of another subscription blocked the sync: %+v", a.subscriptions[1].Rules[0])
				}
			})
		}
	}
}

// Every request to a dead server delays the remaining lists.
func TestScheduledSyncRequestsOnlyWhatIsStillDue(t *testing.T) {
	now := time.Unix(1800000000, 0)
	for _, tc := range []struct {
		name string
		edit func(*App) error
		want []string
	}{
		{"no edits", func(*App) error { return nil }, []string{"https://one.test", "https://two.test", "https://three.test"}},
		{"removed", func(a *App) error {
			_, err := a.RemoveSubscriptionByID(intID.ID{2}, app.SubscriptionRevision{})
			return err
		}, []string{"https://one.test", "https://three.test"}},
		{"disabled", func(a *App) error {
			return editSubscription(a, 2, func(sub *models.Subscription) { sub.Enable = false })
		}, []string{"https://one.test", "https://three.test"}},
		{"new URL", func(a *App) error {
			return editSubscription(a, 2, func(sub *models.Subscription) { sub.URL = "https://new.test" })
		}, []string{"https://one.test", "https://new.test", "https://three.test"}},
		{"synced by hand", func(a *App) error {
			a.subscriptions[1].LastCheck = uint32(now.Unix()) + 5
			return nil
		}, []string{"https://one.test", "https://three.test"}},
		{"failed by hand", func(a *App) error {
			a.subscriptionFailed(intID.ID{2}, "https://two.test", now)
			return nil
		}, []string{"https://one.test", "https://three.test"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := downloadTestApp(nil)
			a.subscriptions[1].Interval = 60
			a.subscriptions = append(a.subscriptions, &models.Subscription{ID: intID.ID{3}, Enable: true, URL: "https://three.test", Interval: 60})
			var requested []string
			a.subscriptionFetch = func(_ context.Context, url, _ string) (string, error) {
				requested = append(requested, url)
				if len(requested) == 1 {
					if err := tc.edit(a); err != nil {
						t.Error(err)
					}
				}
				return "downloaded.example", nil
			}
			if _, err := a.syncDueSubscriptionsTo(context.Background(), now, filepath.Join(t.TempDir(), "config.yaml")); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(requested, tc.want) {
				t.Fatalf("requested %v, want %v", requested, tc.want)
			}
		})
	}
}

// Rules edited after their list was downloaded, while others still are, win
// over that list. The subscription stays due.
func TestRuleEditDuringLaterDownloadIsKept(t *testing.T) {
	now := time.Unix(1800000000, 0)
	a := downloadTestApp(nil)
	a.subscriptions[1].Interval = 60
	a.subscriptionFetch = func(_ context.Context, url, _ string) (string, error) {
		if url == "https://two.test" {
			if err := editSubscription(a, 1, func(sub *models.Subscription) {
				sub.Rules = []*models.SubscriptionRule{{ID: intID.ID{14}, Rule: "downloaded.example", Type: models.RuleTypeDomain, Enable: false}}
			}); err != nil {
				t.Error(err)
			}
		}
		return "downloaded.example", nil
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	for range 2 {
		if _, err := a.syncDueSubscriptionsTo(context.Background(), now, filename); err != nil {
			t.Fatal(err)
		}
		if rules := a.subscriptions[0].Rules; len(rules) != 1 || rules[0].ID != (intID.ID{14}) || rules[0].Enable {
			t.Fatalf("the download switched the rule back on: %+v", rules[0])
		}
		if rules := a.subscriptions[1].Rules; rules[0].Rule != "downloaded.example" {
			t.Fatalf("the other list was lost: %+v", rules[0])
		}
	}
	if a.subscriptions[0].LastCheck != uint32(now.Unix()) {
		t.Fatal("the edited subscription was not downloaded again")
	}
}

// Downloaded text must not pile up until the last server answers, and the
// rules taken from it must not keep it in memory.
func TestDownloadedListsAreNotKeptInMemory(t *testing.T) {
	const listSize, count = 4 << 20, 8
	heap := func() uint64 {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	now := time.Unix(1800000000, 0)
	a := downloadTestApp(nil)
	a.subscriptions = nil
	for i := range byte(count) {
		a.subscriptions = append(a.subscriptions, &models.Subscription{ID: intID.ID{i + 1}, Enable: true, URL: fmt.Sprintf("https://%d.test", i), Interval: 60})
	}
	before, most := heap(), uint64(0)
	a.subscriptionFetch = func(_ context.Context, url, _ string) (string, error) {
		most = max(most, heap())
		return strings.TrimPrefix(url, "https://") + "\n#" + strings.Repeat("x", listSize), nil
	}
	if _, err := a.syncDueSubscriptionsTo(context.Background(), now, filepath.Join(t.TempDir(), "config.yaml")); err != nil {
		t.Fatal(err)
	}
	if after := heap(); max(most, after) > before+listSize {
		t.Fatalf("heap grew from %d to %d KiB during and %d KiB after %d downloads", before>>10, most>>10, after>>10, count)
	}
	if rules := a.subscriptions[count-1].Rules; len(rules) != 1 || rules[0].Rule != "7.test" {
		t.Fatalf("the lists were not applied: %+v", rules)
	}
}

func TestFailedConfigSaveIsRetried(t *testing.T) {
	// A directory in place of the file makes the write fail.
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.Mkdir(filename, 0o700); err != nil {
		t.Fatal(err)
	}
	a := downloadTestApp(nil)
	if err := a.AddGroup(&models.Group{ID: intID.ID{5}, Name: "mine", Interface: "blackhole"}); err != nil {
		t.Fatal(err)
	}
	if err := a.saveConfig(filename); err == nil {
		t.Fatal("the save did not fail")
	}
	if err := os.Remove(filename); err != nil {
		t.Fatal(err)
	}
	a.savePendingConfig(filename)
	loaded := &App{config: constant.DefaultAppConfig}
	if err := loaded.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if len(loaded.userRuleSets) != 1 || loaded.userRuleSets[0].DisplayName() != "mine" {
		t.Fatalf("the group is still not saved: %+v", loaded.userRuleSets)
	}

	// A file that the user has broken is not replaced and needs no retry.
	a.configLoadErr = errors.New("broken")
	if err := a.saveConfig(filename); err == nil || a.configSavePending.Load() {
		t.Fatalf("a refused save: %v, pending=%t", err, a.configSavePending.Load())
	}
}
