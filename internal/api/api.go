// Package api implements the Joplin-compatible sync HTTP API under /api/.
package api

import (
	"log/slog"
	"net/http"
	"time"

	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/clientip"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/metrics"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/securitynotify"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/store"
)

// compatVersion is the Joplin Server version Noplin declares for the
// X-API-MIN-VERSION handshake. Clients currently require >= 2.6.0
// (built-in lock support).
const compatVersion = "3.4.3"

type Server struct {
	cfg     config.Config
	st      store.Store
	log     *slog.Logger
	version string
	mux     *http.ServeMux

	auth    *service.Auth
	items   *service.Items
	delta   *service.Delta
	locks   *service.Locks
	shares  *service.Shares
	limiter         *ratelimit.Limiter
	pubShareLimiter *ratelimit.Limiter
	secNotify       *securitynotify.Notifier
	trust           clientip.Trust
	audit           *audit.Logger
	metrics         *metrics.Metrics
	// settings is the DB-backed runtime toggle layer. Nil until SetSettings
	// runs, in which case featureEnabled falls back to the static config.
	settings *settings.Service
}

// New builds the root HTTP handler. The web UI mounts alongside /api in a
// later phase. nudge, when non-nil, is the share reconciler's wakeup channel:
// the item write path pings it after touching a shared item.
func New(cfg config.Config, st store.Store, log *slog.Logger, version string, nudge chan<- struct{}) http.Handler {
	return NewServer(cfg, st, log, version, nudge).Handler()
}

// NewServer builds the API server. Handler() returns the wrapped http.Handler.
// It is exported so the serve boot flow can attach a metrics recorder and share
// one items/quota configuration.
func NewServer(cfg config.Config, st store.Store, log *slog.Logger, version string, nudge chan<- struct{}) *Server {
	items := service.NewItems(st, cfg.MaxItemSize)
	if nudge != nil {
		items.SetShareSyncNudge(nudge)
	}
	trust, _ := clientip.NewTrust(cfg.Security.TrustedProxies, cfg.Security.TrustedProxyCount)
	window, err := cfg.LoginWindow()
	if err != nil {
		window = 15 * time.Minute // fallback; config is validated before New
	}
	delta := service.NewDelta(st, cfg.DeltaLimit)
	delta.SetMaxResponseBytes(cfg.DeltaMaxResponseBytes)
	// Delta-with-items defaults to the static config; SetSettings upgrades the
	// toggle to the DB-backed runtime setting (the admin kill switch).
	delta.SetWithItems(func() bool { return cfg.Features.DeltaWithItems })
	shares := service.NewShares(st)
	shares.SetItems(items)
	s := &Server{
		cfg: cfg, st: st, log: log, version: version,
		mux:     http.NewServeMux(),
		auth:    service.NewAuth(st, cfg.SessionTTL()),
		items:   items,
		delta:   delta,
		locks:   service.NewLocks(st, cfg.LockTTL()),
		shares:  shares,
		limiter: ratelimit.New(cfg.Security.LoginMaxAttempts, window),
		trust:   trust,
		audit:   audit.New(st, log),
	}
	s.routes()
	return s
}

// Items exposes the server's item write path so the boot flow can wire the
// quota provider once and reuse it.
func (s *Server) Items() *service.Items { return s.items }

// Shares exposes the server's sharing control plane so the boot flow can wire
// the invite notifier once and reuse it.
func (s *Server) Shares() *service.Shares { return s.shares }

// SetSettings upgrades runtime toggles to the DB-backed settings layer: the
// admin UI's "Delta with items" switch takes effect without a restart.
func (s *Server) SetSettings(set *settings.Service) {
	if set == nil {
		return
	}
	s.settings = set
	s.delta.SetWithItems(func() bool {
		return set.Bool(settings.FeatureDeltaWithItems, s.cfg.Features.DeltaWithItems)
	})
}

// featureEnabled mirrors the web handler's gate so an admin kill switch means
// the same thing on both surfaces. Turning "publishing" off in /admin/settings
// must stop the sync API from minting public links too, not just the web form.
func (s *Server) featureEnabled(name string) bool {
	static := map[string]bool{
		"publishing":     s.cfg.Features.Publishing,
		"folder_sharing": s.cfg.Features.FolderSharing,
	}[name]
	if s.settings == nil {
		return static
	}
	switch name {
	case "publishing":
		return s.settings.Bool(settings.FeaturePublishing, static)
	case "folder_sharing":
		return s.settings.Bool(settings.FeatureFolderSharing, static)
	}
	return static
}

// SetLoginLimiter replaces the server's own limiter with a shared instance.
//
// The web UI and the sync API authenticate the same accounts, so they must
// draw on ONE per-account failure budget: with two independent limiters an
// attacker simply alternates surfaces for double the guesses, and a throttle
// triggered on one surface does not apply to the other. cmd/noplin/serve.go
// builds the shared limiter and injects it into both. nil is ignored.
func (s *Server) SetLoginLimiter(l *ratelimit.Limiter) {
	if l != nil {
		s.limiter = l
	}
}

// SetPublicShareLimiter injects the unauthenticated public-share GET limiter.
func (s *Server) SetPublicShareLimiter(l *ratelimit.Limiter) {
	if l != nil {
		s.pubShareLimiter = l
	}
}

// SetSecurityNotify wires rate-limit audit/email alerting.
func (s *Server) SetSecurityNotify(n *securitynotify.Notifier) {
	s.secNotify = n
}

func (s *Server) rateLimitHit(r *http.Request, kind, detail string) {
	if s.secNotify != nil {
		s.secNotify.RateLimitHit(r.Context(), kind, s.trust.From(r), detail)
	}
}

// SetMetrics attaches a metrics recorder; nil disables instrumentation.
func (s *Server) SetMetrics(m *metrics.Metrics) { s.metrics = m }

// Handler returns the middleware-wrapped API handler.
func (s *Server) Handler() http.Handler { return s.withMiddleware(s.mux) }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/ping", s.handlePing)
	s.mux.HandleFunc("POST /api/sessions", s.handleSessionCreate)

	// Item routes need hand-rolled path parsing (names may contain "/" and
	// the "root:/<name>:" addressing form), so a prefix route dispatches.
	s.mux.HandleFunc("/api/items/", s.authed(s.handleItems))

	s.mux.HandleFunc("PUT /api/batch_items", s.authed(s.handleBatchPut))
	s.mux.HandleFunc("DELETE /api/batch_items", s.authed(s.handleBatchDelete))

	s.mux.HandleFunc("POST /api/locks", s.authed(s.handleLockAcquire))
	s.mux.HandleFunc("GET /api/locks", s.authed(s.handleLockList))
	s.mux.HandleFunc("DELETE /api/locks/{name}", s.authed(s.handleLockRelease))

	s.mux.HandleFunc("POST /api/shares", s.authed(s.handleShareCreate))
	s.mux.HandleFunc("GET /api/shares", s.authed(s.handleSharesList))
	// Public: fetching a published note's metadata needs no session.
	s.mux.HandleFunc("GET /api/shares/{id}", s.handleShareGet)
	s.mux.HandleFunc("DELETE /api/shares/{id}", s.authed(s.handleShareDelete))
	s.mux.HandleFunc("POST /api/shares/{id}/users", s.authed(s.handleShareUserAdd))
	s.mux.HandleFunc("GET /api/shares/{id}/users", s.authed(s.handleShareRecipientsList))

	s.mux.HandleFunc("GET /api/share_users", s.authed(s.handleShareUsersList))
	s.mux.HandleFunc("PATCH /api/share_users/{id}", s.authed(s.handleShareUserRespond))
	s.mux.HandleFunc("DELETE /api/share_users/{id}", s.authed(s.handleShareUserDelete))

	s.mux.HandleFunc("GET /api/users/{email}/public_key", s.authed(s.handleUserPublicKey))

	s.mux.HandleFunc("POST /api/events", s.authed(s.handleEvents))
	if s.cfg.Env == "dev" {
		s.mux.HandleFunc("POST /api/debug", s.authed(s.handleDebug))
	}
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"status":  "ok",
		"message": "Noplin Server is running",
	})
}

// authed wraps a handler with X-API-AUTH session authentication. Failures
// are 403 (not 401): Joplin clients re-login automatically on 403.
func (s *Server) authed(next func(http.ResponseWriter, *http.Request, *model.User)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sessionID := r.Header.Get("X-API-AUTH")
		user, _, err := s.auth.SessionUser(r.Context(), sessionID, model.SessionAPI)
		if err != nil {
			s.writeError(w, r, err)
			return
		}
		// A must-change (temporary) password must not sync even via an
		// already-minted session. Today every writer of the flag also revokes
		// sessions in the same transaction, so this is belt-and-suspenders —
		// but it makes the guarantee structural rather than a convention three
		// call sites have to remember. The message matches the no-session case
		// so a held session id learns nothing new.
		if user == nil || user.MustChangePassword {
			s.writeError(w, r, errForbidden("Your session has expired. Please login again."))
			return
		}
		next(w, r, user)
	}
}

// itemJSON is the item representation the sync API exposes.
type itemJSON struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	UpdatedTime int64  `json:"updated_time"`
	CreatedTime int64  `json:"created_time"`
}

func toItemJSON(it *model.Item) itemJSON {
	return itemJSON{ID: it.ID, Name: it.Name, UpdatedTime: it.UpdatedTime, CreatedTime: it.CreatedTime}
}
