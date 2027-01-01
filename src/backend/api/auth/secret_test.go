package auth

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

// A full disk or a power loss during the first login leaves a part of the file,
// or a file of the right length without its content.
func TestDamagedSecretFileIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), secretFileName)
	whole := []byte(base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, secretSize)))
	load := func(data []byte) []byte {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		secret, err := loadOrCreateSecret(path)
		if err != nil || len(secret) != secretSize {
			t.Fatalf("%q: secret of %d bytes, %v", data, len(secret), err)
		}
		if stored, err := loadOrCreateSecret(path); err != nil || !bytes.Equal(secret, stored) {
			t.Fatalf("%q: the secret was not stored: %v", data, err)
		}
		return secret
	}
	intact := load(whole)
	if !bytes.Equal(intact, load(append(whole, '\n'))) {
		t.Error("an intact secret was replaced")
	}
	for n := range whole {
		if bytes.Equal(intact, load(whole[:n])) {
			t.Errorf("a part of %d characters was accepted", n)
		}
	}
	load(make([]byte, len(whole)))
}
