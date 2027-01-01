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

	"github.com/rs/zerolog/log"
)

const (
	secretFileName = "auth_secret"
	secretSize     = 32
)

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
	// A write that a full disk or a power loss has interrupted leaves an empty or
	// a cut file. A new secret only ends the sessions, but without one nobody
	// could log in.
	secret, decodeErr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if decodeErr == nil && len(secret) == secretSize {
		return secret, nil
	}
	if err == nil {
		log.Warn().Str("file", secretPath).Msg("replacing a damaged login key, all users have to log in again")
	}

	secret = make([]byte, secretSize)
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
