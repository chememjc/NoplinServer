package web

import (
	"encoding/json"
	"net/http"
	"regexp"

	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/serial"
)

// jedIdentifierRe matches Joplin's encrypted-blob header ("JED" + 2-digit
// header-template version), mirroring EncryptionService.isValidHeaderIdentifier.
var jedIdentifierRe = regexp.MustCompile(`^JED\d\d`)

// isEncryptedCipherText reports whether s begins with a valid JED header. Used
// as a save guard so the encrypted path never accepts plaintext.
func isEncryptedCipherText(s string) bool {
	return jedIdentifierRe.MatchString(s)
}

// End-to-end-encryption (E2EE) web endpoints. The server is deliberately
// KEY-BLIND: it only ever hands the browser the *already-encrypted* item
// ciphertext and the (also-encrypted) master-key blobs, and it only ever
// stores ciphertext the browser sends back. The master password, the derived
// keys and the plaintext never reach any of these handlers — decryption and
// re-encryption happen entirely in the browser (static/vendor/e2ee).

// e2eeMasterKey is a master-key entry as the browser needs it. `content` is the
// master key ENCRYPTED with the user's E2EE master password (exactly what a
// Joplin client downloads from a sync target); the server cannot read it.
type e2eeMasterKey struct {
	ID               string `json:"id"`
	EncryptionMethod int    `json:"encryption_method"`
	Content          string `json:"content"`
	Checksum         string `json:"checksum"`
}

// e2eeRawResponse is everything the browser needs to decrypt one item.
type e2eeRawResponse struct {
	JopID             string          `json:"jop_id"`
	Encrypted         bool            `json:"encrypted"`
	CipherText        string          `json:"cipher_text"`
	ActiveMasterKeyID string          `json:"active_master_key_id"`
	MasterKeys        []e2eeMasterKey `json:"master_keys"`
}

// loadMasterKeys reads the user's info.json (the sync metadata blob Joplin
// maintains) and returns its master-key entries plus the active id. All master
// key content is itself encrypted, so this leaks nothing.
func (h *Handler) loadMasterKeys(r *http.Request, userID string) ([]e2eeMasterKey, string, error) {
	it, err := h.st.Read().ItemByName(r.Context(), userID, "info.json")
	if err != nil {
		return nil, "", err
	}
	if it == nil {
		return nil, "", nil
	}
	var info struct {
		ActiveMasterKeyID struct {
			Value string `json:"value"`
		} `json:"activeMasterKeyId"`
		MasterKeys []struct {
			ID               string `json:"id"`
			EncryptionMethod int    `json:"encryption_method"`
			Content          string `json:"content"`
			Checksum         string `json:"checksum"`
		} `json:"masterKeys"`
	}
	if err := json.Unmarshal(it.Content, &info); err != nil {
		return nil, "", nil // malformed/absent => treated as "no keys"
	}
	out := make([]e2eeMasterKey, 0, len(info.MasterKeys))
	for _, mk := range info.MasterKeys {
		out = append(out, e2eeMasterKey{ID: mk.ID, EncryptionMethod: mk.EncryptionMethod, Content: mk.Content, Checksum: mk.Checksum})
	}
	return out, info.ActiveMasterKeyID.Value, nil
}

// handleNoteRaw (GET /notes/{jopID}/raw) returns the item's stored ciphertext
// plus the master-key blobs so the browser can decrypt it locally.
func (h *Handler) handleNoteRaw(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil || it.JopType != model.JopNote {
		http.Error(w, "note not found", http.StatusNotFound)
		return
	}
	resp := e2eeRawResponse{JopID: jopID, Encrypted: it.JopEncryptionApplied}
	if it.JopEncryptionApplied {
		doc, err := serial.ParseDoc(it.Content)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		ct, _ := doc.GetProp("encryption_cipher_text")
		resp.CipherText = ct
		mks, active, err := h.loadMasterKeys(r, user.ID)
		if err != nil {
			h.serverError(w, r, err)
			return
		}
		resp.MasterKeys = mks
		resp.ActiveMasterKeyID = active
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleNoteSaveEncrypted (POST /notes/{jopID}/raw) stores a browser-produced
// JED ciphertext blob into the note item, updating only the ciphertext and the
// updated_time. It refuses anything that is not a valid encrypted item, so the
// plaintext edit path can never be routed here by accident.
func (h *Handler) handleNoteSaveEncrypted(w http.ResponseWriter, r *http.Request, user *model.User, sess *model.Session) {
	jopID := r.PathValue("jopID")
	it, err := h.st.Read().ItemByJopID(r.Context(), user.ID, jopID)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	if it == nil || it.JopType != model.JopNote {
		http.Error(w, "note not found", http.StatusNotFound)
		return
	}
	if !it.JopEncryptionApplied {
		http.Error(w, "note is not encrypted", http.StatusBadRequest)
		return
	}
	cipherText := r.PostFormValue("cipher_text")
	// Guard: only accept a well-formed JED blob (never plaintext).
	if !isEncryptedCipherText(cipherText) {
		http.Error(w, "not a valid encrypted item", http.StatusBadRequest)
		return
	}
	doc, err := serial.ParseDoc(it.Content)
	if err != nil {
		h.serverError(w, r, err)
		return
	}
	doc.SetProp("encryption_cipher_text", cipherText)
	doc.SetProp("encryption_applied", "1")
	doc.SetProp("updated_time", serial.FormatTime(h.now()))

	if _, err := h.items.Save(r.Context(), user, jopID+".md", doc.Bytes(), ""); err != nil {
		h.log.Error("web: encrypted save failed", "jop_id", jopID, "err", err)
		http.Error(w, "could not save: "+err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}
