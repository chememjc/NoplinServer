package api

import (
	"encoding/json"
	"net/http"
	"runtime/debug"
	"time"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// statusRecorder captures the response status for access logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		defer func() {
			if p := recover(); p != nil {
				s.log.Error("panic", "path", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
				writeJSON(rec, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
			}
			s.log.Debug("request",
				"method", r.Method, "path", r.URL.Path,
				"status", rec.status, "dur", time.Since(start).String())
		}()

		r.Body = http.MaxBytesReader(rec, r.Body, s.cfg.MaxRequestSize)
		next.ServeHTTP(rec, r)
	})
}
