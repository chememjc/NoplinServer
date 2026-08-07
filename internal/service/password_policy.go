// Password policy validation for web/CLI password *set* paths. Existing
// hashes are never re-checked (grandfathering).
package service

import (
	"fmt"
	"unicode"

	"curtisanalytical.com/noplin/internal/settings"
)

// Password policy setting keys (admin Settings UI).
const (
	PasswordMinLength      = "password.min_length"
	PasswordRequireUpper   = "password.require_upper"
	PasswordRequireLower   = "password.require_lower"
	PasswordRequireDigit   = "password.require_digit"
	PasswordRequireSpecial = "password.require_special"
)

// DefaultMinPasswordLen matches the historical floor when settings are unset.
const DefaultMinPasswordLen = 8

// PasswordPolicy is the effective complexity rules for new passwords.
type PasswordPolicy struct {
	MinLength      int
	RequireUpper   bool
	RequireLower   bool
	RequireDigit   bool
	RequireSpecial bool
}

// PolicyFromSettings loads policy from the live settings service (or defaults).
func PolicyFromSettings(set *settings.Service) PasswordPolicy {
	p := PasswordPolicy{MinLength: DefaultMinPasswordLen}
	if set == nil {
		return p
	}
	p.MinLength = int(set.Int(PasswordMinLength, int64(DefaultMinPasswordLen)))
	if p.MinLength < 1 {
		p.MinLength = DefaultMinPasswordLen
	}
	// Cap absurd values (bcrypt input limit is 72 bytes anyway).
	if p.MinLength > 72 {
		p.MinLength = 72
	}
	p.RequireUpper = set.Bool(PasswordRequireUpper, false)
	p.RequireLower = set.Bool(PasswordRequireLower, false)
	p.RequireDigit = set.Bool(PasswordRequireDigit, false)
	p.RequireSpecial = set.Bool(PasswordRequireSpecial, false)
	return p
}

// ValidatePassword reports whether password meets p. Empty error = OK.
func ValidatePassword(password string, p PasswordPolicy) error {
	if len(password) < p.MinLength {
		return fmt.Errorf("password must be at least %d characters", p.MinLength)
	}
	var hasUpper, hasLower, hasDigit, hasSpecial bool
	for _, r := range password {
		switch {
		case unicode.IsUpper(r):
			hasUpper = true
		case unicode.IsLower(r):
			hasLower = true
		case unicode.IsDigit(r):
			hasDigit = true
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			hasSpecial = true
		}
	}
	if p.RequireUpper && !hasUpper {
		return fmt.Errorf("password must include an uppercase letter")
	}
	if p.RequireLower && !hasLower {
		return fmt.Errorf("password must include a lowercase letter")
	}
	if p.RequireDigit && !hasDigit {
		return fmt.Errorf("password must include a digit")
	}
	if p.RequireSpecial && !hasSpecial {
		return fmt.Errorf("password must include a special character")
	}
	return nil
}
