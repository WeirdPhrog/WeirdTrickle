package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSkinResponses(t *testing.T) {
	base := t.TempDir()
	skin := filepath.Join(base, "default")
	if err := os.MkdirAll(filepath.Join(skin, "assets"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"index.html", "assets/index.html", "assets/app-abc12345.js", "manifest.json", "font.woff2"} {
		if err := os.WriteFile(filepath.Join(skin, file), []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		path, mime, cache string
	}{
		{"/", "text/html", "no-store"},
		{"/assets", "text/html", "no-store"},
		{"/assets/app-abc12345.js", "application/javascript", "public, max-age=31536000, immutable"},
		{"/manifest.json", "application/json", "no-cache"},
		{"/font.woff2", "font/woff2", "no-cache"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			w := httptest.NewRecorder()
			serveSkin(base, "default", w, httptest.NewRequest(method, tc.path, nil))
			if w.Code != 200 || w.Header().Get("Content-Type") != tc.mime || w.Header().Get("Cache-Control") != tc.cache || w.Header().Get("Content-Length") != "4" {
				t.Fatalf("%s %s: %d %v", method, tc.path, w.Code, w.Header())
			}
			if method == http.MethodHead && w.Body.Len() != 0 || method == http.MethodGet && w.Body.String() != "test" {
				t.Fatalf("%s %s: bad body %q", method, tc.path, w.Body)
			}
		}
	}
	for _, name := range []string{"", ".", "..", "../default", "other/default", "other\\default", "bad\x00name", "absent"} {
		w := httptest.NewRecorder()
		serveSkin(base, name, w, httptest.NewRequest(http.MethodHead, "/", nil))
		if w.Code != 404 || w.Body.Len() != 0 {
			t.Fatalf("skin %q: %d %q", name, w.Code, w.Body)
		}
	}
}

func TestHeadRouteAndAPIAuth(t *testing.T) {
	a := &browserTestApp{}
	a.config.HTTPWeb.Auth.Enabled = true
	handler := newHTTPHandler(a)
	for path, status := range map[string]int{"/missing.js": 404, "/api/v1/groups": 401} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodHead, "http://router.test"+path, nil))
		if w.Code != status || status == 404 && w.Body.Len() != 0 {
			t.Fatalf("HEAD %s: %d %q", path, w.Code, w.Body)
		}
	}
}
