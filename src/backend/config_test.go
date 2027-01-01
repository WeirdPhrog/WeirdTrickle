package magitrickle

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"magitrickle/constant"
	"magitrickle/models"
	"magitrickle/utils/intID"
)

func TestShippedDefaultConfigsLoad(t *testing.T) {
	for platform, directory := range map[string]string{"entware": "usr/share", "openwrt": "var/lib"} {
		t.Run(platform, func(t *testing.T) {
			filename := filepath.Join("..", "..", "files", platform, directory, "magitrickle", "config.yaml")
			if err := CheckConfig(filename); err != nil {
				t.Fatal(err)
			}
			loaded := &App{config: constant.DefaultAppConfig}
			if err := loaded.loadConfig(filename); err != nil {
				t.Fatalf("fresh installation cannot load %s: %v", filename, err)
			}
			if len(loaded.userRuleSets) == 0 {
				t.Fatal("shipped example group was not loaded")
			}
		})
	}
}

// The first start has no settings, and must be able to save them later.
func TestMissingConfigCanBeSaved(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := errors.Join(a.loadConfig(filename), a.saveConfig(filename), CheckConfig(filename)); err != nil {
		t.Fatal(err)
	}
}

func TestConfigRoundTripAcrossForkVersions(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	a.config.HTTPWeb.AllowedHosts = []string{"router.example"}
	a.config.SubscriptionFetchInterface = "nwg1"
	group := &models.Group{ID: intID.ID{1}, Name: "exception", Interface: "nwg1", Enable: true, Color: "#112233", Rules: []*models.Rule{{ID: intID.ID{2}, Name: "Метка: #1", Type: models.RuleTypeDomain, Rule: "example.com", Enable: true}}}
	if err := a.AddGroup(group); err != nil {
		t.Fatal(err)
	}
	sub := &models.Subscription{ID: intID.ID{3}, Name: "ASN", URL: "https://example.com/asn", Interface: "nwg0", Enable: true, Interval: 3600, Rules: []*models.SubscriptionRule{{ID: intID.ID{4}, Type: models.RuleTypeSubnet, Rule: "192.0.2.0/24", Enable: false}}}
	if err := a.AddSubscription(sub); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := a.saveConfig(filename); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte("configVersion: "+constant.ConfigVersion)) {
		t.Fatal("release version leaked into schema version")
	}
	for _, version := range []string{"0.7.0", "0.8.0", "2026.10.14.4"} {
		t.Run(version, func(t *testing.T) {
			input := bytes.Replace(data, []byte("configVersion: "+constant.ConfigVersion), []byte("configVersion: "+version), 1)
			if err := os.WriteFile(filename, input, 0600); err != nil {
				t.Fatal(err)
			}
			if err := CheckConfig(filename); err != nil {
				t.Fatal(err)
			}
			if after, err := os.ReadFile(filename); err != nil || !bytes.Equal(input, after) {
				t.Fatal("configuration check modified the file")
			}
			loaded := &App{config: constant.DefaultAppConfig}
			if err := loaded.loadConfig(filename); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(loaded.Config(), a.Config()) {
				t.Fatal("application settings changed across restart")
			}
			if len(loaded.userRuleSets) != 1 || !reflect.DeepEqual(loaded.userRuleSets[0].Model(), group) {
				t.Fatal("group changed across restart")
			}
			if len(loaded.subscriptions) != 1 {
				t.Fatal("subscriptions lost across restart")
			}
			loadedSub := *loaded.subscriptions[0]
			loadedSub.Generation = sub.Generation // every load starts a new one
			if !reflect.DeepEqual(&loadedSub, sub) {
				t.Fatal("subscription changed across restart")
			}
			if err := loaded.saveConfig(filename); err != nil {
				t.Fatal(err)
			}
			reloaded := &App{}
			if err := reloaded.loadConfig(filename); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestEmptySkinUsesDefault(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(filename, []byte("configVersion: 0.7.0\napp: {httpWeb: {skin: ''}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a := &App{config: constant.DefaultAppConfig}
	if err := a.loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	if a.Config().HTTPWeb.Skin != "default" {
		t.Fatal("empty skin did not fall back to default")
	}
}

func TestInvalidConfigLeavesExistingGroupsIntact(t *testing.T) {
	a := &App{}
	group := &models.Group{ID: intID.ID{1}, Name: "keep"}
	if err := a.AddGroup(group); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	if err := CheckConfig(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("check missing config: %v", err)
	}
	for _, data := range []string{
		"configVersion: 0.7.0\ngroups: [\n",
		"configVersion: 1.0.0\ngroups: []\n",
		"configVersion: 0.7.0\ngroups: [null]\n",
		"configVersion: 0.7.0\napp: {dnsProxy: {maxConcurrent: 0}}\n",
		"configVersion: 0.7.0\napp: {dnsProxy: {timeout: 0}}\n",
		"configVersion: 0.7.0\napp: {netfilter: {ipset: {additionalTTL: -1s}}}\n",
		"configVersion: 0.7.0\nsubscriptions: [null]\n",
		"configVersion: 0.7.0\nsubscriptions: [{interface: direct}]\n",
		"configVersion: 0.7.0\nsubscriptions: [{id: '01020304'}, {id: '01020304'}]\n",
		"configVersion: 0.7.0\napp: {httpWeb: {allowedHosts: ['*.example.com']}}\n",
		"configVersion: 0.7.0\napp: {httpWeb: {skin: '../other'}}\n",
		"configVersion: 0.7.0\ngroups:\n  - rules:\n      - {type: subnet, rule: 203.0.113.1/33, enable: true}\n",
		"configVersion: 0.7.0\nsubscriptions:\n  - rules:\n      - {type: subnet6, rule: 203.0.113.0/24, enable: true}\n",
		"configVersion: 0.7.0\ngroups:\n  - rules:\n      - {type: unsupported, rule: example.com, enable: true}\n",
		"configVersion: 0.7.0\nsubscriptions:\n  - rules:\n      - {type: unsupported, rule: example.com, enable: true}\n",
	} {
		if err := os.WriteFile(filename, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		checkErr := CheckConfig(filename)
		if err := a.loadConfig(filename); err == nil || checkErr == nil || err.Error() != checkErr.Error() {
			t.Fatalf("invalid config %q: load=%v check=%v", data, err, checkErr)
		}
		if len(a.userRuleSets) != 1 || a.userRuleSets[0].Model() != group {
			t.Fatal("invalid config destroyed current groups")
		}
	}
}

func TestPartialConfigWriteLeavesOriginalIntact(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	fail := errors.New("disk full")
	err := writeConfigAtomically(path, func(w io.Writer) error {
		if _, err := io.WriteString(w, "partial"); err != nil {
			return err
		}
		return fail
	})
	if !errors.Is(err, fail) {
		t.Fatalf("write: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
		t.Fatalf("original changed: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("temporary file left behind: %v, %v", entries, err)
	}
}

func TestConcurrentConfigSaveAndGroupEdits(t *testing.T) {
	a := &App{config: constant.DefaultAppConfig}
	if err := a.AddGroup(&models.Group{ID: intID.ID{1}}); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(t.TempDir(), "config.yaml")
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 20; n++ {
				if err := a.UpdateGroup(&models.Group{ID: intID.ID{1}, Name: strings.Repeat("x", n*100)}); err != nil {
					t.Error(err)
					return
				}
				if err := a.saveConfig(filename); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := (&App{}).loadConfig(filename); err != nil {
		t.Fatal(err)
	}
	a.configLoadErr = errors.New("bad config")
	before, _ := os.ReadFile(filename)
	if err := a.saveConfig(filename); err == nil {
		t.Fatal("overwrote unreadable config")
	}
	after, _ := os.ReadFile(filename)
	if !bytes.Equal(before, after) {
		t.Fatal("config changed on failed save")
	}
}
