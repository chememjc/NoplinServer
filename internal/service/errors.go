// Package service implements Noplin's domain logic: the single item write
// path shared by the sync API, web UI and JEX import; delta pagination;
// lock arbitration; and authentication.
package service

import (
	"errors"
	"fmt"
)

var (
	// ErrMalformed: uploaded Joplin item content failed validation (422).
	ErrMalformed = errors.New("malformed item")
	// ErrTooLarge: content exceeds the per-user or global size limit (413).
	ErrTooLarge = errors.New("item too large")
	// ErrQuotaExceeded: the owner's total stored bytes would exceed their
	// quota (413).
	ErrQuotaExceeded = errors.New("storage quota exceeded")
	// ErrResyncRequired: delta cursor unknown or expired (400 + code).
	ErrResyncRequired = errors.New("resync required")
	// ErrHasExclusiveLock / ErrHasSyncLock: lock conflicts (409 + code).
	ErrHasExclusiveLock = errors.New("exclusive lock is active")
	ErrHasSyncLock      = errors.New("sync lock is active")
	// ErrInvalidLock: bad lock parameters (422).
	ErrInvalidLock = errors.New("invalid lock parameters")
	// ErrBadCredentials: login failed (403).
	ErrBadCredentials = errors.New("invalid email or password")

	// ErrPasswordChangeRequired reports a login with a valid but
	// admin-flagged-temporary password: the account must set a new password
	// through the web UI before the credential works anywhere else (notably
	// the sync API, which cannot render the forced-change page).
	ErrPasswordChangeRequired = errors.New("password change required")
	// ErrNotFound: a referenced share, recipient or item does not exist (404).
	ErrNotFound = errors.New("not found")
	// ErrUnknownRecipient reports a share invite naming an email with no
	// account. It wraps ErrNotFound so the sync API keeps answering 404
	// (wire invariant).
	ErrUnknownRecipient = fmt.Errorf("%w: unknown recipient", ErrNotFound)
	// ErrForbidden: the requester is not permitted to perform the action (403).
	ErrForbidden = errors.New("forbidden")
	// ErrShareNotAllowed: the item cannot be shared/published as requested,
	// e.g. a non-root folder or wrong item type (422).
	ErrShareNotAllowed = errors.New("share not allowed")
	// ErrDuplicate: the recipient is already invited to the share (409).
	ErrDuplicate = errors.New("already exists")

	// ErrConflict is returned by SaveIfUnchanged when the item was modified
	// (or deleted) after the caller read it — retry with a fresh read.
	ErrConflict = errors.New("item changed concurrently")
)
