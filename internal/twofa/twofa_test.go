package twofa

import (
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"github.com/pquerna/otp"
	"github.com/pquerna/otp/totp"
)

// testKey is a fixed 32-byte AES key for deterministic encryption tests.
var testKey = func() []byte {
	k := make([]byte, 32)
	for i := range k {
		k[i] = byte(i)
	}
	return k
}()

func newManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(testKey)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestRFC6238Vector checks our TOTP parameters against a published RFC 6238
// appendix B test vector: the ASCII secret "12345678901234567890", SHA-1, at
// Unix time 59 yields 8-digit code 94287082 (and its 6-digit tail, 287082).
func TestRFC6238Vector(t *testing.T) {
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).
		EncodeToString([]byte("12345678901234567890"))
	at := time.Unix(59, 0).UTC()

	code8, err := totp.GenerateCodeCustom(secret, at, totp.ValidateOpts{
		Period: 30, Digits: otp.DigitsEight, Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if code8 != "94287082" {
		t.Fatalf("RFC 6238 T=59 SHA1 8-digit = %q, want 94287082", code8)
	}

	// Our production params are 6 digits, SHA-1, 30s — the 6-digit tail.
	code6, err := totp.GenerateCodeCustom(secret, at, totp.ValidateOpts{
		Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if code6 != "287082" {
		t.Fatalf("RFC 6238 T=59 SHA1 6-digit = %q, want 287082", code6)
	}
}

// TestVerifySkewWindow confirms a code from the adjacent 30s step (±1) still
// verifies, while a far-off step does not.
func TestVerifySkewWindow(t *testing.T) {
	m := newManager(t)
	encSecret, enr, err := m.Generate("Noplin", "user@test.local")
	if err != nil {
		t.Fatal(err)
	}
	secret := enr.Secret

	now := time.Now().UTC()
	opts := totp.ValidateOpts{Period: 30, Digits: otp.DigitsSix, Algorithm: otp.AlgorithmSHA1}

	// Previous step: within the ±1 window Verify allows.
	prev, err := totp.GenerateCodeCustom(secret, now.Add(-30*time.Second), opts)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Verify(encSecret, prev); err != nil || !ok {
		t.Fatalf("code from previous step should verify within skew window (ok=%v err=%v)", ok, err)
	}

	// Far step: outside the window, must fail.
	far, err := totp.GenerateCodeCustom(secret, now.Add(-5*time.Minute), opts)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := m.Verify(encSecret, far); ok {
		t.Fatal("code from a distant step must not verify")
	}
}

// TestEncryptDecryptRoundTrip verifies the AES-GCM secret sealing and that the
// stored form is neither the plaintext nor stable across encryptions (random
// nonce).
func TestEncryptDecryptRoundTrip(t *testing.T) {
	m := newManager(t)
	plain := "JBSWY3DPEHPK3PXP"

	enc1, err := m.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(enc1, plain) {
		t.Fatal("ciphertext must not contain plaintext secret")
	}
	enc2, err := m.Encrypt(plain)
	if err != nil {
		t.Fatal(err)
	}
	if enc1 == enc2 {
		t.Fatal("encryption must use a random nonce (ciphertexts differ)")
	}
	got, err := m.Decrypt(enc1)
	if err != nil || got != plain {
		t.Fatalf("decrypt round-trip = %q err=%v", got, err)
	}

	// A different key cannot decrypt.
	other := make([]byte, 32)
	other[0] = 0xFF
	om, _ := NewManager(other)
	if _, err := om.Decrypt(enc1); err == nil {
		t.Fatal("decrypt with the wrong key must fail")
	}
}

// TestGenerateProducesUsableEnrollment sanity-checks the enrollment material.
func TestGenerateProducesUsableEnrollment(t *testing.T) {
	m := newManager(t)
	enc, enr, err := m.Generate("Noplin", "user@test.local")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(enr.URI, "otpauth://totp/") {
		t.Fatalf("URI = %q, want otpauth://totp/ prefix", enr.URI)
	}
	if !strings.HasPrefix(string(enr.QRDataURI), "data:image/png;base64,") {
		t.Fatalf("QRDataURI = %q, want png data URI", enr.QRDataURI)
	}
	if enr.Secret == "" {
		t.Fatal("enrollment secret must not be empty")
	}
	// The encrypted secret decrypts to the displayed base32 secret.
	dec, err := m.Decrypt(enc)
	if err != nil || dec != enr.Secret {
		t.Fatalf("encrypted secret mismatch: %q vs %q err=%v", dec, enr.Secret, err)
	}
	// A current code for that secret verifies.
	code, err := totp.GenerateCode(enr.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := m.Verify(enc, code); err != nil || !ok {
		t.Fatalf("current code should verify (ok=%v err=%v)", ok, err)
	}
}

func TestGenerateRecoveryCodes(t *testing.T) {
	codes, err := GenerateRecoveryCodes(DefaultRecoveryCodes)
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != DefaultRecoveryCodes {
		t.Fatalf("got %d codes, want %d", len(codes), DefaultRecoveryCodes)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != 11 || c[5] != '-' {
			t.Fatalf("code %q not in xxxxx-xxxxx form", c)
		}
		if seen[c] {
			t.Fatalf("duplicate recovery code %q", c)
		}
		seen[c] = true
	}
}

func TestResolveKeyFromConfigSecretIsStable(t *testing.T) {
	k1, err := ResolveKey("hunter2", "")
	if err != nil {
		t.Fatal(err)
	}
	k2, _ := ResolveKey("hunter2", "")
	if len(k1) != 32 {
		t.Fatalf("key length = %d, want 32", len(k1))
	}
	if string(k1) != string(k2) {
		t.Fatal("same config secret must derive the same key")
	}
}

func TestResolveKeyGeneratesAndPersistsFile(t *testing.T) {
	dir := t.TempDir()
	k1, err := ResolveKey("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) != 32 {
		t.Fatalf("key length = %d, want 32", len(k1))
	}
	k2, err := ResolveKey("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if string(k1) != string(k2) {
		t.Fatal("key must persist across calls (read back from file)")
	}
}
