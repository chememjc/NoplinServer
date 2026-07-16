// Package api implements the Joplin-compatible sync HTTP API under /api/.
package api

import (
	"log/slog"
	"net/http"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/store"
)

type Server struct {
	cfg     config.Config
	st      store.Store
	log     *slog.Logger
	version string
	mux     *http.ServeMux
}

// New builds the root HTTP handler. The web UI mounts alongside /api in a
// later phase.
func New(cfg config.Config, st store.Store, log *slog.Logger, version string) http.Handler {
	s := &Server{cfg: cfg, st: st, log: log, version: version, mux: http.NewServeMux()}
	s.routes()
	return s.withMiddleware(s.mux)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/ping", s.handlePing)
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"message": "Noplin Server is running",
	})
}
