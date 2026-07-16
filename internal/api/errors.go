package api

import (
	"errors"
	"net/http"
)

// Error codes that Joplin clients match on literally. Do not change them.
const (
	CodeResyncRequired   = "resyncRequired"
	CodeHasExclusiveLock = "hasExclusiveLock"
	CodeHasSyncLock      = "hasSyncLock"
	CodeIsReadOnly       = "isReadOnly"
)

// Error is an API error rendered as {"error": message, "code"?: code} with
// the given HTTP status.
type Error struct {
	HTTPCode int    `json:"httpCode"`
	Code     string `json:"code,omitempty"`
	Message  string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

func errBadRequest(msg string) *Error   { return &Error{HTTPCode: http.StatusBadRequest, Message: msg} }
func errForbidden(msg string) *Error    { return &Error{HTTPCode: http.StatusForbidden, Message: msg} }
func errNotFound(msg string) *Error     { return &Error{HTTPCode: http.StatusNotFound, Message: msg} }
func errTooLarge(msg string) *Error     { return &Error{HTTPCode: http.StatusRequestEntityTooLarge, Message: msg} }
func errUnprocessable(msg string) *Error {
	return &Error{HTTPCode: http.StatusUnprocessableEntity, Message: msg}
}
func errConflict(code, msg string) *Error {
	return &Error{HTTPCode: http.StatusConflict, Code: code, Message: msg}
}
func errResyncRequired() *Error {
	return &Error{HTTPCode: http.StatusBadRequest, Code: CodeResyncRequired,
		Message: "Delta cursor is invalid or too old. A full sync is required."}
}

// errorBody is the wire format of an API error.
type errorBody struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// writeError renders err. Unknown error types become opaque 500s.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *Error
	if !errors.As(err, &apiErr) {
		s.log.Error("internal error", "method", r.Method, "path", r.URL.Path, "err", err)
		apiErr = &Error{HTTPCode: http.StatusInternalServerError, Message: "internal server error"}
	}
	writeJSON(w, apiErr.HTTPCode, errorBody{Error: apiErr.Message, Code: apiErr.Code})
}
