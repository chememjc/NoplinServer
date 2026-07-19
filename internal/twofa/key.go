package twofa

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// secretKeyFile is the on-disk fallback key filename inside the data dir.
const secretKeyFile = "secret.key"

// ResolveKey returns the 32-byte server key used to encrypt TOTP secrets at
// rest. If configSecret is non-empty it is stretched with SHA-256. Otherwise a
// persistent random key is read from (or created in, on first run)
// <dataDir>/secret.key.
func ResolveKey(configSecret, dataDir string) ([]byte, error) {
	if configSecret != "" {
		h := sha256.Sum256([]byte(configSecret))
		return h[:], nil
	}
	path := filepath.Join(dataDir, secretKeyFile)
	if b, err := os.ReadFile(path); err == nil {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b))); err == nil && len(raw) == 32 {
			return raw, nil
		}
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("twofa: create data dir: %w", err)
	}
	if err := os.WriteFile(path, []byte(base64.StdEncoding.EncodeToString(key)), 0o600); err != nil {
		return nil, fmt.Errorf("twofa: write secret key: %w", err)
	}
	return key, nil
}
