package auth

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// A full disk or a power loss during the first login leaves an empty file.
func TestEmptySecretFileIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), secretFileName)
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	created, err := loadOrCreateSecret(path)
	if err != nil || len(created) != 32 {
		t.Fatalf("secret of %d bytes, %v", len(created), err)
	}
	if stored, err := loadOrCreateSecret(path); err != nil || !bytes.Equal(created, stored) {
		t.Fatalf("the secret was not stored: %v", err)
	}
}
