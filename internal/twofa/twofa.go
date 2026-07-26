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
	"html/template"
	"image/png"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

// base32NoPad matches the encoding authenticator apps and pquerna/otp use for
// the shared secret.
var base32NoPad = base32.StdEncoding.WithPadding(base32.NoPadding)

// totpPeriod is the code lifetime in seconds — the interoperable default, and
// also the width of one "step" for replay tracking.
const totpPeriod = 30

// Manager derives enrollment material and verifies codes. It holds the 32-byte
// AES key used to encrypt secrets at rest and is safe for concurrent use.
type Manager struct {
	key []byte
	// now is the clock, overridable in tests to pin a TOTP step.
	now func() time.Time
}

// NewManager returns a Manager using key (which must be 32 bytes for AES-256).
func NewManager(key []byte) (*Manager, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("twofa: key must be 32 bytes, got %d", len(key))
	}
	return &Manager{key: key, now: time.Now}, nil
}

// Enrollment is the material shown to a user while setting up 2FA.
type Enrollment struct {
	Secret string // base32 shared secret (manual-entry fallback)
	URI    string // otpauth://totp/... provisioning URI
	// QRDataURI is a data:image/png;base64,... rendering of URI.
	//
	// It is typed template.URL rather than string because html/template's URL
	// filter only permits http, https, mailto and relative references — a
	// plain string here is rewritten to "#ZgotmplZ" and the QR silently never
	// renders, pushing every enrolling user onto the type-the-base32-secret
	// fallback. The value is server-generated PNG base64 with no user input in
	// it, so marking it safe is sound.
	QRDataURI template.URL
}

// Generate creates a fresh secret for account under issuer, returning the
// encrypted-for-storage secret plus the enrollment material to display.
func (m *Manager) Generate(issuer, account string) (encSecret string, enr *Enrollment, err error) {
	key, err := totp.Generate(totp.GenerateOpts{
		Issuer:      issuer,
		AccountName: account,
		Period:      totpPeriod,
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
		Period:      totpPeriod,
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
		QRDataURI: template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())),
	}, nil
}

// Verify reports whether code is a valid current TOTP for the encrypted
// secret, allowing a ±1 step (30s) clock skew.
func (m *Manager) Verify(encSecret, code string) (bool, error) {
	ok, _, err := m.VerifyWithStep(encSecret, code)
	return ok, err
}

// VerifyWithStep is Verify, additionally reporting which time step the code
// belongs to.
//
// The caller needs the step to enforce one-time use. Validation accepts a ±1
// step skew, so a single 6-digit code is valid for about 90 seconds and — with
// nothing recording that it was used — can be replayed any number of times
// within that window by anyone who observes it. RFC 6238 §5.2 requires
// accepting a given code only once per user; persisting the step is what makes
// that possible (see store.SetLastTOTPStep).
//
// Steps are probed newest-first so a code that is somehow valid for two steps
// is attributed to the later one, which is the conservative choice: it burns
// the wider window rather than leaving a replayable remainder.
func (m *Manager) VerifyWithStep(encSecret, code string) (bool, int64, error) {
	secret, err := m.Decrypt(encSecret)
	if err != nil {
		return false, 0, err
	}
	opts := totp.ValidateOpts{
		Period:    totpPeriod,
		Skew:      0, // each candidate step is tested explicitly
		Digits:    otp.DigitsSix,
		Algorithm: otp.AlgorithmSHA1,
	}
	now := m.now()
	for _, offset := range []int64{totpPeriod, 0, -totpPeriod} {
		t := now.Add(time.Duration(offset) * time.Second)
		ok, err := totp.ValidateCustom(code, secret, t, opts)
		if err != nil {
			// A malformed code is a failed attempt, not a server error.
			continue
		}
		if ok {
			return true, t.Unix() / totpPeriod, nil
		}
	}
	return false, 0, nil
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
