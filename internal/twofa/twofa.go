// Package twofa implements standard TOTP (RFC 6238) two-factor authentication
// for Noplin: secret generation, otpauth:// enrollment URIs, server-rendered
// QR codes, code verification with a ±1 step skew window, and one-time
// recovery-code generation.
//
// The TOTP parameters are the interoperable defaults (HMAC-SHA1, 6 digits,
// 30-second period) so Bitwarden, Aegis, Google Authenticator, 1Password and
// every other standards-compliant authenticator work unmodified.
//
// Secrets are never stored in the clear: Encrypt/Decrypt wrap the base32
// secret with AES-GCM under a server key (see ResolveKey), and only the
// base64(nonce+ciphertext) form is persisted in users.totp_secret.
package twofa

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image/png"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

// base32NoPad matches the encoding authenticator apps and pquerna/otp use for
// the shared secret.
var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// Manager derives enrollment material and verifies codes. It holds the 32-byte
// AES key used to encrypt secrets at rest and is safe for concurrent use.
type Manager struct {
	key []byte
}

// NewManager returns a Manager using key (which must be 32 bytes for AES-256).
func NewManager(key []byte) (*Manager, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("twofa: key must be 32 bytes, got %d", len(key))
	}
	return &Manager{key: key}, nil
}

// Enrollment is the material shown to a user while setting up 2FA.
type Enrollment struct {
	Secret    string // base32 shared secret (manual-entry fallback)
	URI       string // otpauth://totp/... provisioning URI
	QRDataURI string // data:image/png;base64,... QR of URI
}

// Generate creates a fresh secret for account under issuer, returning the
// encrypted-for-storage secret plus the enrollment material to display.
func (m *Manager) Generate(issuer, account string) (encSecret string, enr *Enrollment, err error) {
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: account,
		Period:      30,
		SecretSize:  20,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return "", nil, err
	}
	enc, err := m.Encrypt(key.Secret())
	if err != nil {
		return "", nil, err
	}
	enr, err = enrollmentFromKey(key)
	if err != nil {
		return "", nil, err
	}
	return enc, enr, nil
}

// EnrollmentFromEnc rebuilds the enrollment material for a secret already
// stored (encrypted) against a user, so the setup page can re-display the QR
// while enrollment is pending.
func (m *Manager) EnrollmentFromEnc(issuer, account, encSecret string) (*Enrollment, error) {
	secret, err := m.Decrypt(encSecret)
	if err != nil {
		return nil, err
	}
	raw, err := base32NoPad.DecodeString(secret)
	if err != nil {
		return nil, fmt.Errorf("twofa: bad stored secret: %w", err)
	}
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: account,
		Period:      30,
		Secret:      raw,
		Digits:      otp.DigitsSix,
		Algorithm:   otp.AlgorithmSHA1,
	})
	if err != nil {
		return nil, err
	}
	return enrollmentFromKey(key)
}

func enrollmentFromKey(key *otp.Key) (*Enrollment, error) {
	img, err := key.Image(256, 256)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return &Enrollment{
		Secret:    key.Secret(),
		URI:       key.URL(),
		QRDataURI: "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes()),
	}, nil
}

// Verify reports whether code is a valid current TOTP for the encrypted
// secret, allowing a ±1 step (30s) clock skew.
func (m *Manager) Verify(encSecret, code string) (bool, error) {
	secret, err := m.Decrypt(encSecret)
	if err != nil {
		return false, err
	}
	// totp.Validate uses Period 30, Skew 1, 6 digits, SHA1 — exactly our params.
	return totp.Validate(code, secret), nil
}

// --- encryption at rest ----------------------------------------------------

// Encrypt AES-GCM seals plaintext and returns base64(nonce+ciphertext).
func (m *Manager) Encrypt(plaintext string) (string, error) {
	gcm, err := m.gcm()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt reverses Encrypt.
func (m *Manager) Decrypt(enc string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		return "", err
	}
	gcm, err := m.gcm()
	if err != nil {
		return "", err
	}
	ns := gcm.NonceSize()
	if len(data) < ns {
		return "", errors.New("twofa: ciphertext too short")
	}
	plain, err := gcm.Open(nil, data[:ns], data[ns:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func (m *Manager) gcm() (cipher.AEAD, error) {
	block, err := aes.NewCipher(m.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// --- recovery codes --------------------------------------------------------

// DefaultRecoveryCodes is how many one-time codes an enrollment produces.
const DefaultRecoveryCodes = 10

// GenerateRecoveryCodes returns n random codes formatted "xxxxx-xxxxx" (10 hex
// chars, ~40 bits each). Callers hash these before storage.
func GenerateRecoveryCodes(n int) ([]string, error) {
	codes := make([]string, n)
	for i := range codes {
		var b [5]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		s := hex.EncodeToString(b[:]) // 10 chars
		codes[i] = s[:5] + "-" + s[5:]
	}
	return codes, nil
}
