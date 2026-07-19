package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
)

// E2EE key endpoints for browser-side folder-share key sealing. Everything
// here keeps the server key-blind: the ppk private key and every master key
// travel only in their at-rest encrypted form (password- or RSA-sealed), and
// the one write endpoint accepts only ciphertext-shaped entries.

// e2eeKeysResponse hands the browser its own key material for seal/unseal
// flows. PPK and MasterKeys are passed through VERBATIM from the user's
// info.json so the browser can spread unknown entity fields (created_time,
// source_application, ...) into re-encrypted entries the way Joplin clients
// do.
type e2eeKeysResponse struct {
	PPK               json.RawMessage `json:"ppk"` // null when the user has no keypair
	ActiveMasterKeyID string          `json:"activeMasterKeyId"`
	MasterKeys        json.RawMessage `json:"masterKeys"` // [] when absent
}

// handleE2EEKeys (GET /e2ee/keys) returns the caller's own ppk (public key +
// password-encrypted private key) and master-key entries from their info.json.
func (h *Handler) handleE2EEKeys(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("folder_sharing") {
		http.NotFound(w, r)
		return
	}
	resp := e2eeKeysResponse{PPK: json.RawMessage("null"), MasterKeys: json.RawMessage("[]")}
	it, err := h.st.Read().ItemByName(r.Context(), user.ID, "info.json")
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it != nil && it.UserID == user.ID {
		var info struct {
			PPK struct {
				Value json.RawMessage `json:"value"`
			} `json:"ppk"`
			ActiveMasterKeyID struct {
				Value string `json:"value"`
			} `json:"activeMasterKeyId"`
			MasterKeys json.RawMessage `json:"masterKeys"`
		}
		if err := json.Unmarshal(it.Content, &info); err == nil {
			if len(info.PPK.Value) > 0 {
				resp.PPK = info.PPK.Value
			}
			if len(info.MasterKeys) > 0 {
				resp.MasterKeys = info.MasterKeys
			}
			resp.ActiveMasterKeyID = info.ActiveMasterKeyID.Value
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleE2EERecipientKey (GET /e2ee/recipient_key?email=) returns an invite
// recipient's public key half so the owner's browser can seal a folder key to
// it. Same shape as the sync API's /api/users/{email}/public_key.
func (h *Handler) handleE2EERecipientKey(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("folder_sharing") {
		http.NotFound(w, r)
		return
	}
	email := r.URL.Query().Get("email")
	if email == "" {
		http.Error(w, "email required", http.StatusBadRequest)
		return
	}
	ppk, err := h.shares.PublicKeyForEmail(r.Context(), email)
	if err != nil && !errors.Is(err, service.ErrNotFound) {
		h.serverError(w, r, err)
		return
	}
	// An unknown email answers exactly like a known user without a ppk
	// (empty fields), so this endpoint cannot be used to enumerate accounts.
	// The invite itself still reports unknown recipients — that check happens
	// against a submitted invitation, not a free probe.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": ppk.PpkID, "keySize": ppk.KeySize, "publicKey": ppk.PublicKey,
	})
}

// masterKeyIDRe matches Joplin master-key / ppk ids (32-char nanoid-ish).
var masterKeyIDRe = regexp.MustCompile(`^[A-Za-z0-9]{16,64}$`)

// validSealedOrReencryptedEntry sanity-checks a masterKeys[] entry the browser
// wants stored: a JSON object with a plausible id, a known encryption_method
// and ciphertext-shaped (JSON, non-empty) content. Returns the entry id.
func validSealedOrReencryptedEntry(raw string) (string, bool) {
	var entry struct {
		ID               string `json:"id"`
		EncryptionMethod int    `json:"encryption_method"`
		Content          string `json:"content"`
	}
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		return "", false
	}
	if !masterKeyIDRe.MatchString(entry.ID) {
		return "", false
	}
	if entry.EncryptionMethod < 1 || entry.EncryptionMethod > 10 {
		return "", false
	}
	// Content must itself be a JSON object (an encrypted block, an SJCL blob,
	// or a {ppkId, ciphertext} seal) — never plaintext key material.
	var block map[string]json.RawMessage
	if err := json.Unmarshal([]byte(entry.Content), &block); err != nil || len(block) == 0 {
		return "", false
	}
	return entry.ID, true
}

// handleE2EEMasterKeyAdd (POST /e2ee/master_keys) upserts one master-key entry
// into the caller's OWN info.json, preserving every other byte of it. Used by
// the share-accept flow to install the unsealed folder key (re-encrypted with
// the recipient's master password) so all their devices pick it up via sync.
// The server never creates info.json — a client must have set the account up.
func (h *Handler) handleE2EEMasterKeyAdd(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	if !h.featureEnabled("folder_sharing") {
		http.NotFound(w, r)
		return
	}
	raw := r.PostFormValue("master_key")
	entryID, ok := validSealedOrReencryptedEntry(raw)
	if !ok {
		http.Error(w, "not a valid encrypted master-key entry", http.StatusBadRequest)
		return
	}

	// Read-modify-write with optimistic concurrency: a syncing client may
	// rewrite info.json between our read and write, and a lost update here
	// would silently drop master-key material. SaveIfUnchanged detects that
	// and we retry against the fresh content.
	for attempt := 0; ; attempt++ {
		it, err := h.st.Read().ItemByName(r.Context(), user.ID, "info.json")
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		if it == nil || it.UserID != user.ID {
			http.Error(w, "no sync data yet: set this account up with a Joplin client first", http.StatusNotFound)
			return
		}

		newContent, httpErr := upsertMasterKeyEntry(it.Content, entryID, raw)
		if httpErr != "" {
			http.Error(w, httpErr, http.StatusConflict)
			return
		}

		_, err = h.items.SaveIfUnchanged(r.Context(), user, "info.json", newContent, "", it.UpdatedTime)
		if err == nil {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
			return
		}
		if errors.Is(err, service.ErrConflict) && attempt < 3 {
			continue // info.json moved under us; re-read and re-apply
		}
		// Persistent conflicts or a client sync holding a write lock.
		h.log.Warn("web: master-key install failed", "user", user.ID, "err", err)
		http.Error(w, "could not update sync data (a client may be syncing — retry): "+err.Error(), http.StatusConflict)
		return
	}
}

// upsertMasterKeyEntry surgically upserts one masterKeys[] entry (by id) into
// an info.json document, preserving every other key's bytes verbatim. It
// returns the new content, or a non-empty user-facing error string.
func upsertMasterKeyEntry(content []byte, entryID, raw string) ([]byte, string) {
	var info map[string]json.RawMessage
	if err := json.Unmarshal(content, &info); err != nil {
		return nil, "info.json is not valid JSON"
	}
	var keys []json.RawMessage
	if mkRaw, ok := info["masterKeys"]; ok && len(mkRaw) > 0 {
		if err := json.Unmarshal(mkRaw, &keys); err != nil {
			return nil, "info.json masterKeys is not a list"
		}
	}
	replaced := false
	for i := range keys {
		var e struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(keys[i], &e) == nil && e.ID == entryID {
			keys[i] = json.RawMessage(raw)
			replaced = true
			break
		}
	}
	if !replaced {
		keys = append(keys, json.RawMessage(raw))
	}
	mkBytes, err := json.Marshal(keys)
	if err != nil {
		return nil, "could not encode master keys"
	}
	info["masterKeys"] = mkBytes
	newContent, err := json.Marshal(info)
	if err != nil {
		return nil, "could not encode info.json"
	}
	return newContent, ""
}
