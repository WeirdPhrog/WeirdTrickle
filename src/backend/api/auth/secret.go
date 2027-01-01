package auth

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"magitrickle/constant"
)

const secretFileName = "auth_secret"

var (
	secretLock  sync.Mutex
	secretValue []byte
)

// LoadAppSecret tries again after an error, for example when the disk was full.
func LoadAppSecret() ([]byte, error) {
	secretLock.Lock()
	defer secretLock.Unlock()
	if secretValue == nil {
		secret, err := loadOrCreateSecret(filepath.Join(constant.AppStateDir, secretFileName))
		if err != nil {
			return nil, err
		}
		secretValue = secret
	}
	return secretValue, nil
}

func loadOrCreateSecret(secretPath string) ([]byte, error) {
	data, err := os.ReadFile(secretPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("failed to read auth secret: %w", err)
	}
	// An interrupted write leaves an empty file. No token depends on it yet.
	if trimmed := strings.TrimSpace(string(data)); trimmed != "" {
		decoded, err := base64.StdEncoding.DecodeString(trimmed)
		if err != nil {
			return nil, fmt.Errorf("failed to decode auth secret: %w", err)
		}
		return decoded, nil
	}

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("failed to generate auth secret: %w", err)
	}
	encoded := base64.StdEncoding.EncodeToString(secret)
	if err := os.MkdirAll(filepath.Dir(secretPath), 0700); err != nil {
		return nil, fmt.Errorf("failed to create auth secret dir: %w", err)
	}
	if err := os.WriteFile(secretPath, []byte(encoded), 0600); err != nil {
		return nil, fmt.Errorf("failed to write auth secret: %w", err)
	}
	return secret, nil
}
