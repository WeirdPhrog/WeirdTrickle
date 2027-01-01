//go:build testing

package magitrickle

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
	"magitrickle/utils/iptables"
	"magitrickle/utils/netfilterTools"
)

type reloadExecutable struct {
	*iptables.FakeIPTables
	reads  int
	failAt int
}

func (e *reloadExecutable) Save() ([]byte, error) {
	e.reads++
	if e.reads == e.failAt {
		return nil, errors.New("synthetic kernel reload failure")
	}
	return e.FakeIPTables.Save()
}

func TestReloadRollsBackSubscriptionsGroupsAndConfig(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	a.publishConfigLocked()
	oldGroup := &models.Group{ID: intID.ID{1}, Name: "old group", Enable: false, Color: "#ffffff"}
	oldSub := &models.Subscription{ID: intID.ID{2}, Name: "old sub", Enable: false, URL: "https://old.example/list"}
	if err := a.AddGroup(oldGroup); err != nil {
		t.Fatal(err)
	}
	if err := a.AddSubscription(oldSub); err != nil {
		t.Fatal(err)
	}
	e := &reloadExecutable{FakeIPTables: iptables.NewFakeIPTables(iptables.ProtocolIPv4), failAt: 2}
	a.nfHelper = &netfilterTools.Helper{ChainPrefix: "MT_", IPTables4: iptables.NewIPTables(e)}
	a.enabled.Store(true)
	a.ready.Store(true)
	defer a.enabled.Store(false)
	filename := filepath.Join(t.TempDir(), "config.yaml")
	data := []byte("configVersion: 0.7.0\napp:\n  logLevel: debug\n  httpWeb:\n    allowedHosts: [router.example]\nsubscriptions:\n  - {id: '02000000', name: new sub, url: 'https://new.example/list', enable: false}\ngroups:\n  - {id: '01000000', name: new group, enable: false}\n")
	if err := os.WriteFile(filename, data, 0600); err != nil {
		t.Fatal(err)
	}
	previous := a.Config()
	if err := a.loadConfig(filename); err == nil {
		t.Fatal("kernel failure was ignored")
	}
	if !reflect.DeepEqual(previous, a.Config()) || a.subscriptions[0] != oldSub || a.userRuleSets[0].Model() != oldGroup {
		t.Fatal("failed reload changed working state")
	}
	if a.configDNSRules != nil {
		t.Fatal("failed transaction retained pending DNS rules")
	}
	if err := a.saveConfig(filename); err == nil {
		t.Fatal("background save would overwrite unapplied manual config")
	}
	if err := a.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if a.subscriptions[0].Name != "new sub" || a.userRuleSets[0].Model().Name != "new group" || a.Config().LogLevel != "debug" || a.Config().HTTPWeb.AllowedHosts[0] != "router.example" {
		t.Fatal("valid retry did not commit all changes")
	}
	if err := a.saveConfig(filename); err != nil {
		t.Fatal("successful reload did not clear save guard:", err)
	}
}

func TestReloadRejectsStartupSettingsBeforeChangingState(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	a.publishConfigLocked()
	a.enabled.Store(true)
	a.ready.Store(true)
	defer a.enabled.Store(false)
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filename, []byte("configVersion: 0.7.0\napp:\n  httpWeb:\n    host: {port: 9999}\n  logLevel: debug\n"), 0600); err != nil {
		t.Fatal(err)
	}
	previous := a.Config()
	if err := a.loadConfig(filename); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("error=%v", err)
	}
	if !reflect.DeepEqual(previous, a.Config()) {
		t.Fatal("rejected network settings were published")
	}
}

// A reload treats a missing key like a restart, also if the old value is in use.
func TestReloadReturnsDeletedSettingsToDefaults(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	load := func(app string) error {
		t.Helper()
		if err := os.WriteFile(filename, []byte("configVersion: 0.7.0\napp:\n"+app), 0600); err != nil {
			t.Fatal(err)
		}
		return a.loadConfig(filename)
	}
	const port = "  dnsProxy: {host: {port: 5353}}\n"
	if err := load(port + "  logLevel: debug\n  showAllInterfaces: true\n  httpWeb: {auth: {enabled: true}, allowedHosts: [router.example]}\n"); err != nil {
		t.Fatal(err)
	}
	a.nfHelper = &netfilterTools.Helper{ChainPrefix: "MT_", IPTables4: iptables.NewIPTables(iptables.NewFakeIPTables(iptables.ProtocolIPv4))}
	a.enabled.Store(true)
	a.ready.Store(true)
	defer a.enabled.Store(false)
	if err := load(port); err != nil {
		t.Fatal(err)
	}
	want := constant.DefaultAppConfig
	want.DNSProxy.Host.Port = 5353
	if got := a.Config(); !reflect.DeepEqual(got, want) {
		t.Errorf("deleted settings are still in use:\n got %+v\nwant %+v", got, want)
	}
	if err := load("  logLevel: debug\n"); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Errorf("a deleted port was accepted without a restart: %v", err)
	}
	if got := a.Config(); !reflect.DeepEqual(got, want) {
		t.Errorf("the rejected file changed the settings: %+v", got)
	}
}

// Groups and subscriptions that are no longer in the file are gone, as after a restart.
func TestReloadRemovesListsWithoutTheirSection(t *testing.T) {
	const header = "configVersion: 0.7.0\n"
	for _, lists := range []string{"", "groups:\nsubscriptions:\n", "groups: null\nsubscriptions: null\n", "groups: []\nsubscriptions: []\n"} {
		a := &App{config: constant.DefaultAppConfig}
		filename := filepath.Join(t.TempDir(), "config.yaml")
		for i, data := range []string{
			"groups:\n  - {id: '01000000', name: group}\nsubscriptions:\n  - {id: '02000000', name: sub, url: 'https://example.com/list'}\n",
			lists,
		} {
			if err := os.WriteFile(filename, []byte(header+data), 0600); err != nil {
				t.Fatal(err)
			}
			if err := a.loadConfig(filename); err != nil {
				t.Fatal(err)
			}
			if want := 1 - i; len(a.userRuleSets) != want || len(a.subscriptions) != want {
				t.Errorf("%q: %d groups and %d subscriptions, want %d", data, len(a.userRuleSets), len(a.subscriptions), want)
			}
		}
	}
}

func TestReloadValidatesAllowedHostsBeforeApplying(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filename, []byte("configVersion: 0.7.0\napp:\n  httpWeb:\n    allowedHosts: ['*.example.com']\n  logLevel: debug\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.loadConfig(filename); err == nil {
		t.Fatal("wildcard Host accepted")
	}
	if a.Config().LogLevel != constant.DefaultAppConfig.LogLevel {
		t.Fatal("invalid host changed config")
	}
}

func TestReloadRequiresRunningService(t *testing.T) {
	a := &App{}
	a.enabled.Store(true)
	if err := a.ReloadConfig(); err == nil || a.configLoadErr != nil {
		t.Fatalf("reload during startup: err=%v config error=%v", err, a.configLoadErr)
	}
}

// SIGHUP during downloads waits for them. If a stop comes first, the reload must
// not enable groups again while the rules are being removed.
func TestReloadThatWaitedUntilShutdownChangesNothing(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	old := &models.Group{ID: intID.ID{1}, Name: "old", Color: "#ffffff"}
	if err := a.AddGroup(old); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filename, []byte("configVersion: 0.7.0\ngroups:\n  - {id: '02000000', name: new, interface: nwg0, enable: true}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a.enabled.Store(true) // Still set while Start cleans up, but no longer ready.
	if err := a.loadConfig(filename); !errors.Is(err, errReloadNotReady) {
		t.Fatalf("error=%v", err)
	}
	if len(a.userRuleSets) != 1 || a.userRuleSets[0].Model() != old {
		t.Fatal("late reload changed groups")
	}
	if err := a.saveConfig(filename); err == nil {
		t.Fatal("a save would overwrite edits which were never applied")
	}
}
