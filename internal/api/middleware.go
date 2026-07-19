package api

import (
	"encoding/json"
	"net/http"
	"runtime/debug"
	"strings"
	"time"
)

// routeClass maps a request path to a low-cardinality metric label so per-item
// names and ids never explode the time-series count.
func routeClass(path string) string {
	p := strings.TrimPrefix(path, "/api/")
	switch {
	case p == "ping":
		return "ping"
	case p == "sessions":
		return "sessions"
	case strings.HasPrefix(p, "items"):
		return "items"
	case strings.HasPrefix(p, "batch_items"):
		return "batch_items"
	case strings.HasPrefix(p, "locks"):
		return "locks"
	case strings.HasPrefix(p, "share_users"):
		return "share_users"
	case strings.HasPrefix(p, "shares"):
		return "shares"
	case strings.HasPrefix(p, "users"):
		return "users"
	case p == "events":
		return "events"
	case p == "debug":
		return "debug"
	default:
		return "other"
	}
}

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
			dur := time.Since(start)
			class := routeClass(r.URL.Path)
			s.metrics.ObserveHTTP("api", class, r.Method, rec.status, dur)
			// Sync item transfer counters (single-item item routes only).
			if class == "items" && rec.status < 400 {
				switch r.Method {
				case http.MethodPut:
					s.metrics.SyncUpload()
				case http.MethodGet:
					s.metrics.SyncDownload()
				}
			}
			s.log.Debug("request",
				"method", r.Method, "path", r.URL.Path,
				"status", rec.status, "dur", dur.String())
		}()

		// X-API-MIN-VERSION: the client asserts the minimum server version
		// it needs; absent header means no check (backward compatible).
		if min := r.Header.Get("X-API-MIN-VERSION"); min != "" {
			minV, err := parseSemver(min)
			ours, _ := parseSemver(compatVersion)
			if err == nil && semverLess(ours, minV) {
				writeJSON(rec, http.StatusPreconditionFailed, errorBody{
					Error: "Joplin Server v" + min + " is required but v" + compatVersion + " is installed. Please upgrade Joplin Server.",
				})
				return
			}
		}

		r.Body = http.MaxBytesReader(rec, r.Body, s.cfg.MaxRequestSize)
		next.ServeHTTP(rec, r)
	})
}
