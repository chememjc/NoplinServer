// Package setup implements Noplin's first-run setup wizard: when no usable
// database is configured it serves a minimal UI to choose a backend, test the
// connection, run migrations, and persist the chosen connection string to an
// encrypted bootstrap file. Normal boots then read the DSN from that file.
package setup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"curtisanalytical.com/noplin/internal/config"
)

// Bootstrap is the persisted database connection chosen through the wizard.
type Bootstrap struct {
	Driver   string `json:"driver"`
	DSN      string `json:"dsn"`
	MaxConns int    `json:"max_conns"`
}

// Save encrypts b as JSON with AES-256-GCM under key (32 bytes) and writes it
// to path with 0600 perms. The nonce is prepended to the ciphertext.
func Save(path string, key []byte, b Bootstrap) error {
	plain, err := json.Marshal(b)
	if err != nil {
		return err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return err
	}
	sealed := gcm.Seal(nonce, nonce, plain, nil)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, sealed, 0o600)
}

// Load reads and decrypts the bootstrap file. ok is false (with nil error) when
// the file does not exist.
func Load(path string, key []byte) (b Bootstrap, ok bool, err error) {
	sealed, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return Bootstrap{}, false, nil
	}
	if err != nil {
		return Bootstrap{}, false, err
	}
	gcm, err := newGCM(key)
	if err != nil {
		return Bootstrap{}, false, err
	}
	if len(sealed) < gcm.NonceSize() {
		return Bootstrap{}, false, fmt.Errorf("setup: bootstrap file is corrupt (too short)")
	}
	nonce, ct := sealed[:gcm.NonceSize()], sealed[gcm.NonceSize():]
	plain, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return Bootstrap{}, false, fmt.Errorf("setup: decrypt bootstrap: %w", err)
	}
	if err := json.Unmarshal(plain, &b); err != nil {
		return Bootstrap{}, false, err
	}
	return b, true, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Required reports whether the serve boot flow should enter setup mode. SQLite
// is always usable, so setup is triggered only when an external driver has no
// DSN (and no bootstrap file), or when require_wizard is set and no bootstrap
// file exists yet.
func Required(cfg config.Config, bootstrapExists bool) bool {
	if bootstrapExists {
		return false
	}
	if cfg.Setup.RequireWizard {
		return true
	}
	return cfg.DB.Driver != "" && cfg.DB.Driver != "sqlite" && cfg.DB.DSN == ""
}

// Apply overlays a loaded bootstrap onto cfg.DB and returns the effective
// config used to open the database.
func Apply(cfg config.Config, b Bootstrap) config.Config {
	cfg.DB.Driver = b.Driver
	cfg.DB.DSN = b.DSN
	if b.MaxConns > 0 {
		cfg.DB.MaxConns = b.MaxConns
	}
	return cfg
}
