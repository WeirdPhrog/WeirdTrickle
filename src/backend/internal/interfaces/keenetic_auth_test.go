//go:build entware_kn

package interfaces

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func testKeeneticAPI(t *testing.T, server *httptest.Server, legacy bool) *KeeneticRouterSpecificAPI {
	t.Helper()
	api := NewKeeneticRouterSpecificAPI()
	api.baseURL = server.URL
	api.tokenPath = filepath.Join(t.TempDir(), "rci-token")
	api.legacy = func() bool { return legacy }
	return api
}

func TestKeeneticFirmwareTitle(t *testing.T) {
	for input, want := range map[string]bool{
		"release: 4.02.C.1.0-1\n   title: 4.2.1\n  version: 5.2.3": true,
		"title: 5.1.9": true, "title: 5.01.4": true, "title: 5.0": true,
		"title: 5.2 Beta 1": false, "title: 5.02.1": false, "title: 5.10": false,
		"title: 6.0": false, "title: 5.1bad": false, "release: 5.1.1": false, "version: 4.1": false, "title:": false, "": false,
	} {
		if got, known := legacyKeeneticTitle(input); got != want || (got && !known) {
			t.Errorf("%q: got %v", input, got)
		}
	}
}

func TestKeeneticFirmwareProbeRetry(t *testing.T) {
	for _, tc := range []struct {
		title  string
		legacy bool
	}{{"title: 4.3.1", true}, {"title: 5.2.0", false}} {
		t.Run(tc.title, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				legacy := cachedLegacyFirmware(func() (bool, bool) {
					calls++
					switch calls {
					case 1:
						return false, false // ndmc failed or timed out
					case 2:
						return legacyKeeneticTitle("title: 5.1bad")
					}
					return legacyKeeneticTitle(tc.title)
				})
				if legacy() {
					t.Fatal("anonymous RCI after failed probe")
				}
				time.Sleep(time.Minute - time.Second)
				if legacy() || calls != 1 {
					t.Fatal("retry before cooldown")
				}
				time.Sleep(time.Second)
				if legacy() || calls != 2 {
					t.Fatal("unknown title allowed RCI or skipped retry")
				}
				time.Sleep(time.Minute)
				if legacy() != tc.legacy || calls != 3 {
					t.Fatal("failed to recover")
				}
				time.Sleep(time.Hour)
				if legacy() != tc.legacy || calls != 3 {
					t.Fatal("did not cache recognized firmware")
				}
			})
		})
	}
}

func writeTestToken(t *testing.T, api *KeeneticRouterSpecificAPI, token string) {
	t.Helper()
	if err := os.WriteFile(api.tokenPath, []byte(token), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestKeeneticNoAnonymousProbe(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer server.Close()
	api := testKeeneticAPI(t, server, false)
	check := func() {
		t.Helper()
		if _, err := api.GetIfaceAliases(); err == nil || strings.Contains(err.Error(), "dummySecret") {
			t.Fatalf("invalid error %v", err)
		}
		if calls.Load() != 0 {
			t.Fatal("unexpected RCI request")
		}
	}
	check()
	api.legacy = func() bool { return true }
	for _, token := range []string{"", "\n", "dummySecret\r\nx-ignored: yes", "dummySecret\n\n", "dummySecret\x00", "dummySecret field", strings.Repeat("x", 4097)} {
		writeTestToken(t, api, token)
		check()
	}
	if runtime.GOOS == "linux" {
		writeTestToken(t, api, "dummySecret")
		if err := os.Chmod(api.tokenPath, 0644); err != nil {
			t.Fatal(err)
		}
		check()
	}
}

func TestKeeneticAccessToken(t *testing.T) {
	for _, test := range []struct {
		status int
		path   string
	}{
		{401, "/rci/show/interface"}, {403, "/rci/"},
	} {
		t.Run(fmt.Sprint(test.status), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				token := r.Header.Get("X-NDMA-TKN")
				if token != "oldToken" && token != "newToken" {
					t.Error("missing or invalid token")
				}
				if token == "oldToken" && r.URL.Path == test.path {
					http.Error(w, token, test.status)
					return
				}
				switch r.URL.Path {
				case "/rci/show/interface":
					if r.Method != "GET" {
						t.Error(r.Method)
					}
					fmt.Fprint(w, `{"Wireguard0":{"description":"VPN"}}`)
				case "/rci/":
					if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
						t.Error("missing JSON POST")
					}
					fmt.Fprint(w, `[{"show":{"interface":{"system-name":"nwg0"}}}]`)
				default:
					t.Errorf("unknown path %q", r.URL.Path)
				}
			}))
			defer server.Close()
			api := testKeeneticAPI(t, server, false)
			api.legacy = func() bool { t.Fatal("token must take precedence"); return false }
			writeTestToken(t, api, "oldToken\r\n")
			start := time.Now()
			for range 2 {
				if _, err := api.GetIfaceAliases(); err == nil || strings.Contains(err.Error(), "oldToken") {
					t.Fatalf("unexpected error %v", err)
				}
			}
			const pause = 15 * time.Minute
			if api.retryAfter.Before(start.Add(pause)) || api.retryAfter.After(time.Now().Add(pause)) {
				t.Fatalf("unexpected RCI retry deadline: %v", api.retryAfter)
			}
			want := int32(1)
			if test.path == "/rci/" {
				want = 2
			}
			if calls.Load() != want {
				t.Fatalf("retry after rejection: %d calls", calls.Load())
			}
			api.retryAfter = time.Now().Add(-time.Second)
			if _, err := api.GetIfaceAliases(); err == nil || calls.Load() != 2*want {
				t.Fatal("no retry after cooldown")
			}
			writeTestToken(t, api, "newToken\n")
			got, err := api.GetIfaceAliases()
			if err != nil || got["nwg0"] != "VPN" || calls.Load() != 2*want+2 {
				t.Fatalf("rotation failed %v, %v", got, err)
			}
		})
	}
}

func TestKeeneticRejectRedirect(t *testing.T) {
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer target.Close()
	rci := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer rci.Close()
	api := testKeeneticAPI(t, rci, false)
	writeTestToken(t, api, "secret")
	if _, err := api.GetIfaceAliases(); err == nil || calls.Load() != 0 {
		t.Fatal("followed RCI redirect")
	}
}

func TestKeeneticListWithoutToken(t *testing.T) {
	prev := routerAPI
	t.Cleanup(func() { routerAPI = prev })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected request") }))
	defer server.Close()
	routerAPI = testKeeneticAPI(t, server, false)
	list, err := List(true)
	if err != nil || len(list) == 0 {
		t.Fatalf("system interfaces unavailable %v", err)
	}
	for _, iface := range list {
		if iface.ID == "" || iface.Name != "" {
			t.Errorf("unexpected interface %+v", iface)
		}
	}
}
