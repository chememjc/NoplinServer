package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"curtisanalytical.com/noplin/internal/model"
)

// batchPutMaxBytes caps the summed body sizes of one batch upload.
const batchPutMaxBytes = 1 << 20

// batchBodyMaxBytes is a hard cap on the raw request body of a batch call,
// enforced before JSON decoding so a malicious client can't force the server to
// buffer an oversized document into memory (M2).
const batchBodyMaxBytes = 2 << 20

// batchDeleteMaxItems caps the number of names in one batch delete.
const batchDeleteMaxItems = 100

type batchPutRequest struct {
	Items []struct {
		Name string `json:"name"`
		Body string `json:"body"`
	} `json:"items"`
}

// batchEntryError mirrors the per-item error object clients inspect; the
// httpCode field is required for the client to classify 409/413 rejections.
type batchEntryError struct {
	Message  string `json:"message"`
	HTTPCode int    `json:"httpCode"`
	Code     string `json:"code,omitempty"`
}

type batchEntry struct {
	Item  *itemJSON        `json:"item,omitempty"`
	Error *batchEntryError `json:"error,omitempty"`
}

func toBatchError(err error) *batchEntryError {
	var apiErr *Error
	if !errors.As(mapServiceErr(err), &apiErr) {
		apiErr = &Error{HTTPCode: http.StatusInternalServerError, Message: "internal server error"}
	}
	return &batchEntryError{Message: apiErr.Message, HTTPCode: apiErr.HTTPCode, Code: apiErr.Code}
}

func (s *Server) handleBatchPut(w http.ResponseWriter, r *http.Request, user *model.User) {
	r.Body = http.MaxBytesReader(w, r.Body, batchBodyMaxBytes)
	var req batchPutRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, errBadRequest("invalid request body"))
		return
	}
	total := 0
	for _, it := range req.Items {
		total += len(it.Body)
	}
	if total > batchPutMaxBytes {
		s.writeError(w, r, errTooLarge("batch upload exceeds the 1 MB limit"))
		return
	}

	results := map[string]batchEntry{}
	for _, entry := range req.Items {
		saved, err := s.items.Save(r.Context(), user, entry.Name, []byte(entry.Body), "")
		if err != nil {
			results[entry.Name] = batchEntry{Error: toBatchError(err)}
			continue
		}
		j := toItemJSON(saved)
		results[entry.Name] = batchEntry{Item: &j}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": results, "has_more": false})
}

type batchDeleteRequest struct {
	Items []string `json:"items"`
}

func (s *Server) handleBatchDelete(w http.ResponseWriter, r *http.Request, user *model.User) {
	r.Body = http.MaxBytesReader(w, r.Body, batchBodyMaxBytes)
	var req batchDeleteRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeError(w, r, errBadRequest("invalid request body"))
		return
	}
	if len(req.Items) > batchDeleteMaxItems {
		s.writeError(w, r, errTooLarge("too many items in batch delete"))
		return
	}

	results := map[string]batchEntry{}
	for _, name := range req.Items {
		meta, err := s.st.Read().ItemMetaByName(r.Context(), user.ID, name)
		if err != nil {
			results[name] = batchEntry{Error: toBatchError(err)}
			continue
		}
		if meta == nil {
			results[name] = batchEntry{Error: &batchEntryError{Message: "Not found: " + name, HTTPCode: http.StatusNotFound}}
			continue
		}
		if err := s.items.Delete(r.Context(), user.ID, name); err != nil {
			results[name] = batchEntry{Error: toBatchError(err)}
			continue
		}
		results[name] = batchEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": results, "has_more": false})
}
