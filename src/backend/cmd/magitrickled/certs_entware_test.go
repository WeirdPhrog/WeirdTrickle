//go:build entware

package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUseEntwareCertificates(t *testing.T) {
	dir := t.TempDir()
	bundle, empty := filepath.Join(dir, "bundle.crt"), filepath.Join(dir, "empty.crt")
	for path, data := range map[string]string{bundle: "certificates", empty: ""} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ name, preset, path, want string }{
		{"bundle", "", bundle, bundle},
		{"explicit setting", "/custom.crt", bundle, "/custom.crt"},
		{"missing", "", filepath.Join(dir, "missing.crt"), ""},
		{"empty", "", empty, ""},
		{"directory", "", dir, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SSL_CERT_FILE", tc.preset)
			useEntwareCertificates(tc.path)
			if got := os.Getenv("SSL_CERT_FILE"); got != tc.want {
				t.Fatalf("SSL_CERT_FILE = %q, want %q", got, tc.want)
			}
		})
	}
}
