package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"curtisanalytical.com/noplin/internal/api"
	"curtisanalytical.com/noplin/internal/audit"
	"curtisanalytical.com/noplin/internal/authcost"
	"curtisanalytical.com/noplin/internal/backup"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/metrics"
	"curtisanalytical.com/noplin/internal/ratelimit"
	"curtisanalytical.com/noplin/internal/securitynotify"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/settings"
	"curtisanalytical.com/noplin/internal/setup"
	"curtisanalytical.com/noplin/internal/store/sqldb"
	"curtisanalytical.com/noplin/internal/twofa"
	"curtisanalytical.com/noplin/internal/web"
)

// dbDescription is a log-friendly, secret-free description of the database
// target: the file path for sqlite, or just the driver name for external
// backends (the DSN may contain a password).
func dbDescription(cfg config.Config) string {
	if cfg.DB.Driver == "" || cfg.DB.Driver == "sqlite" {
		return cfg.DBPath()
	}
	return cfg.DB.Driver
}

func newLogger(level string) *slog.Logger { return newLoggerTo(level, os.Stderr) }

func newLoggerTo(level string, w io.Writer) *slog.Logger {
	var l slog.Level
	switch level {
	case "debug":
		l = slog.LevelDebug
	case "warn":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	default:
		l = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l}))
}

// resolveBoot applies the encrypted bootstrap file (if any) onto cfg and, when
// setup mode is required, runs the first-run wizard on cfg.Listen until the
// operator finishes, then re-applies the persisted connection. It returns the
// effective config to open the database with.
func resolveBoot(ctx context.Context, cfg config.Config, key []byte, logger *slog.Logger) (config.Config, error) {
	boot, ok, err := setup.Load(cfg.BootstrapPath(), key)
	if err != nil {
		return cfg, fmt.Errorf("bootstrap: %w", err)
	}
	if ok {
		return setup.Apply(cfg, boot), nil
	}
	if !setup.Required(cfg, false) {
		return cfg, nil
	}

	// Setup mode: serve ONLY the wizard until it completes (or we're signaled).
	logger.Warn("entering first-run setup mode", "listen", cfg.Listen)
	wz := setup.NewWizard(cfg, key, logger)
	// Gate the wizard behind a one-time token so it is not exposed to an
	// unauthenticated visitor on the public listener; only an operator with
	// log/filesystem access can complete first-run setup.
	token, err := wz.ArmToken()
	if err != nil {
		return cfg, fmt.Errorf("setup token: %w", err)
	}
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	// Log where the token is, never what it is. That token authorizes the
	// wizard, which opens a database connection to an operator-supplied host —
	// so it is security-critical, and the log is the wrong place for it:
	// journald, `docker logs` and any log shipper would all retain a copy.
	// The file itself is 0600 and removed once setup completes.
	_ = token
	logger.Warn(fmt.Sprintf("First-run setup is armed. Read the one-time token from the file below, then open %s/setup", baseURL),
		"token_file", cfg.SetupTokenPath())
	srv, timeouts, err := newHTTPServer(cfg, cfg.Listen, wz.Handler())
	if err != nil {
		return cfg, err
	}
	ln, err := listen(srv, timeouts.MaxConns)
	if err != nil {
		return cfg, err
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case err := <-errCh:
		return cfg, err
	case <-ctx.Done():
		srv.Close()
		return cfg, ctx.Err()
	case <-wz.Done():
	}
	// Give the "setup complete" response a moment to flush, then stop the wizard.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srv.Shutdown(shutdownCtx)
	logger.Info("setup complete; starting server")
	return setup.Apply(cfg, wz.Result()), nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml (optional; defaults apply)")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}

	// Redirect stdout/stderr to /dev/null and log to a preserved dup, so a
	// dependency that writes attacker-influenced text to the standard streams
	// from a request handler (treeblood — see siphonThirdPartyStdio) cannot
	// inject or flood the server log. Must happen before the logger is built
	// and before any request handling.
	logger := newLoggerTo(cfg.LogLevel, siphonThirdPartyStdio())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The server key (config secret or generated <data_dir>/secret.key) both
	// encrypts TOTP secrets and the first-run bootstrap file.
	key, err := twofa.ResolveKey(cfg.SecretKey, cfg.DataDir)
	if err != nil {
		return fmt.Errorf("secret key: %w", err)
	}

	// Resolve the database connection: bootstrap file, or the first-run wizard.
	cfg, err = resolveBoot(ctx, cfg, key, logger)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return nil // signaled during setup
	}

	d, err := db.Open(cfg)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Migrate(context.Background()); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	st := sqldb.New(d)
	defer st.Close()

	set := settings.NewService(st)
	auditLog := audit.New(st, logger)

	// Metrics: a recorder is always built (cheap); the endpoint is served on a
	// dedicated listener only when the feature.metrics setting is on.
	met := metrics.New(func() float64 {
		cutoff := time.Now().Add(-cfg.SessionTTL()).UnixMilli()
		n, err := st.Read().CountActiveSessions(context.Background(), cutoff)
		if err != nil {
			return 0
		}
		return float64(n)
	})
	met.SetDBUp(d.Dialect.Name(), true)
	if set.Bool(settings.FeatureMetrics, cfg.Metrics.Enabled) {
		go serveMetrics(ctx, cfg, met, logger)
	}

	// backupNow doubles as the scheduler's job and the web UI's
	// "backup now" action; nil when backups are unavailable (non-SQLite).
	var backupNow func(context.Context) (string, error)
	// The built-in scheduler snapshots via SQLite's VACUUM INTO, which only
	// applies to the SQLite backend. For PostgreSQL/MySQL, use that database's
	// native tooling (pg_dump / mysqldump); a scheduled external-DB dump is a
	// planned follow-up. Gate the scheduler so it never runs an invalid
	// VACUUM against an external server.
	backupIsSQLite := cfg.DB.Driver == "" || cfg.DB.Driver == "sqlite"
	if cfg.Backup.Enabled && !backupIsSQLite {
		logger.Warn("built-in backup scheduler is SQLite-only; disable it and use pg_dump/mysqldump for external databases",
			"driver", cfg.DB.Driver)
	}
	if backupIsSQLite {
		// The runner and manual "backup now" exist whenever the backend
		// supports snapshots; the enabled flag only governs *scheduled* runs
		// and is read live from settings (config value as the default), so
		// an admin can toggle scheduling without a restart.
		fallbackInterval, err := cfg.BackupInterval()
		if err != nil {
			return err
		}
		opts := backup.Options{Dir: cfg.Backup.Dir, Retain: cfg.Backup.Retain, Gzip: cfg.Backup.Gzip}
		runner := backup.NewRunner(func(ctx context.Context) (string, error) {
			path, err := backup.Run(ctx, d.Reader, opts)
			met.BackupResult(time.Now(), err == nil)
			// Persist the outcome for the web UI (account + admin pages).
			// Best-effort: a settings write failure never fails the backup.
			if serr := set.SetInt(ctx, settings.BackupLastRunMS, time.Now().UnixMilli()); serr != nil {
				logger.Warn("backup: recording last-run time failed", "error", serr)
			}
			status := "ok"
			if err != nil {
				status = "error: " + err.Error()
			}
			if serr := set.SetString(ctx, settings.BackupLastStatus, status); serr != nil {
				logger.Warn("backup: recording last-run status failed", "error", serr)
			}
			return path, err
		})
		backupNow = func(ctx context.Context) (string, error) {
			if err := runner.Do(ctx); err != nil {
				return "", err
			}
			return runner.Status().LastPath, nil
		}
		provider := func() backup.Schedule {
			enabled := set.Bool(settings.BackupEnabled, cfg.Backup.Enabled)
			s, err := backup.ScheduleFromValues(
				enabled,
				set.Int(settings.BackupIntervalValue, 0),
				set.String(settings.BackupIntervalUnit, ""),
				set.String(settings.BackupAnchorTime, ""),
				fallbackInterval)
			if err != nil {
				// Unreachable via the validated admin handler; guard against
				// hand-edited rows by falling back to the config interval —
				// but honor the stored enabled flag so a bad interval row
				// never re-arms scheduling an admin turned off.
				logger.Warn("backup: invalid stored schedule, using config interval", "error", err)
				return backup.Schedule{Enabled: enabled, Interval: fallbackInterval, AnchorHour: 2}
			}
			return s
		}
		go backup.ScheduleLoop(ctx, logger, provider, runner.Do)
		logger.Info("backup scheduler ready", "default_interval", fallbackInterval, "dir", cfg.Backup.Dir, "retain", cfg.Backup.Retain)
	}

	retention := service.NewRetention(st, cfg.ChangeTTL(), cfg.SessionTTL(), logger)
	go retention.Schedule(ctx, time.Hour)

	// The share reconciler keeps user_items fan-out rows in sync with share
	// membership; item write paths ping its nudge channel for prompt passes.
	shareSync := service.NewShareSync(st, logger, 0)
	shareSync.SetOnPass(met.ReconcilerPass)
	go shareSync.Schedule(ctx)
	logger.Info("share reconciler enabled")

	// /api/* is the Joplin sync protocol; everything else is the web UI
	// (when enabled).
	root := http.NewServeMux()
	apiSrv := api.NewServer(cfg, st, logger, version, shareSync.Nudge())
	apiSrv.SetMetrics(met)
	apiSrv.SetSettings(set)
	// One login limiter across both surfaces. The web UI and the sync API
	// authenticate the same accounts, so a per-account failure budget only
	// works if they share it — otherwise an attacker alternates surfaces for
	// double the guesses, and a throttle on one does not apply to the other.
	loginWindow, err := cfg.LoginWindow()
	if err != nil {
		return err
	}
	loginLimiter := ratelimit.New(cfg.Security.LoginMaxAttempts, loginWindow)
	apiSrv.SetLoginLimiter(loginLimiter)
	pubShareMax := cfg.PublicShareMaxAttemptsEffective()
	if pubShareMax <= 0 {
		pubShareMax = cfg.Security.LoginMaxAttempts * 5
	}
	pubShareLimiter := ratelimit.New(pubShareMax, loginWindow)
	apiSrv.SetPublicShareLimiter(pubShareLimiter)
	authcost.Configure(cfg.Security.LoginBcryptConcurrency)
	appName := "Noplin"
	if set != nil {
		if n := set.String(settings.BrandingAppName, ""); n != "" {
			appName = n
		}
	}
	secNotify := securitynotify.New(auditLog, st, set, logger, appName, cfg.BaseURL)
	apiSrv.SetSecurityNotify(secNotify)
	go secNotify.ScheduleDaily(ctx)
	// The API and web share one quota provider (global default from settings).
	quotaProvider := func() int64 {
		return set.Int(settings.QuotaDefaultMaxTotalSize, cfg.Quota.DefaultMaxTotalSize)
	}
	apiSrv.Items().SetDefaultQuota(quotaProvider)
	root.Handle("/api/", apiSrv.Handler())

	if cfg.Web.Enabled {
		auth := service.NewAuth(st, cfg.SessionTTL())
		items := service.NewItems(st, cfg.MaxItemSize)
		items.SetShareSyncNudge(shareSync.Nudge())
		items.SetDefaultQuota(quotaProvider)
		shares := service.NewShares(st)
		shares.SetItems(items)

		// 2FA: build the manager/service from the resolved server key.
		mgr, err := twofa.NewManager(key)
		if err != nil {
			return err
		}
		issuer := cfg.TwoFA.Issuer
		if issuer == "" {
			if u, err := url.Parse(cfg.BaseURL); err == nil && u.Host != "" {
				issuer = u.Host
			} else {
				issuer = "Noplin"
			}
		}
		twoFA := service.NewTwoFA(st, mgr, issuer)
		// Seal recoverable publish-link passwords with the server key, reusing
		// the 2FA cipher. Only the web Shares stores plaintext; the sync API's
		// Shares never does, so it is deliberately left without a sealer.
		shares.SetSecretSealer(twoFA)

		// Email delivery reads the runtime SMTP settings on every send (nil
		// mailer => the handler builds a dynamic settings-backed sender). The
		// config file's [smtp] section is seeded into the settings exactly
		// once, on a database that has never stored any smtp.* key; from
		// then on the admin settings page is authoritative.
		webH := web.NewHandler(cfg, st, auth, items, shares, twoFA, nil, set, auditLog, logger, backupNow)
		webH.SetLoginLimiter(loginLimiter)
		webH.SetPublicShareLimiter(pubShareLimiter)
		webH.SetSecurityNotify(secNotify)
		webH.SetDBHandle(d)
		webH.SetMetrics(met)
		webH.SetVersion(version)
		if err := webH.SeedSMTPFromConfig(ctx); err != nil {
			logger.Error("smtp settings seeding failed", "err", err)
		}
		// Wire security-alert emails through the same dynamic SMTP path as
		// password-reset (admin settings are live).
		secNotify.SetMailer(func() email.Sender { return webH.Mailer() })
		// The api server owns a separate service.Shares; give it the web
		// handler's mail dispatcher so sync-API invites notify recipients too.
		apiSrv.Shares().SetInviteNotifier(webH.InviteNotifier())
		root.Handle("/", webH)
		logger.Info("web ui enabled", "twofa", cfg.TwoFA.Enabled,
			"public_share_rate_limit", pubShareMax,
			"login_bcrypt_concurrency", cfg.Security.LoginBcryptConcurrency)
	} else {
		// Web UI disabled: no mailer configuration exists, so no invite notifier.
		root.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
	}

	// Rate limiting and audit attribution are only as good as the client IP.
	// Behind a reverse proxy with no trust policy configured, every request
	// resolves to the proxy's own address: all clients share one rate-limit
	// bucket and the audit log records the proxy for every event.
	if !cfg.ProxyTrustConfigured() {
		logger.Warn("security.trusted_proxies is not configured: if this server sits behind a reverse proxy, " +
			"every request will be attributed to the proxy's address (shared rate-limit buckets, useless audit IPs). " +
			"Set security.trusted_proxies (or NOPLIN_SECURITY_TRUSTED_PROXIES) to the proxy's CIDR.")
	}
	if w := db.InsecureTransportWarning(cfg.DB); w != "" {
		logger.Warn("insecure database transport: " + w)
	}
	if cfg.Env == "dev" {
		logger.Warn("env is \"dev\": the CSRF origin check falls open when a request carries neither " +
			"Origin nor Referer, and POST /api/debug is mounted. Never run a public deployment this way.")
	}

	srv, timeouts, err := newHTTPServer(cfg, cfg.Listen, root)
	if err != nil {
		return err
	}
	ln, err := listen(srv, timeouts.MaxConns)
	if err != nil {
		return err
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("noplin server listening", "addr", cfg.Listen, "version", version, "db", dbDescription(cfg))
		// Log the size ceilings that are actually in force. A container
		// deployment can silently drop a limit (a value set in .env that
		// docker-compose.yml never lists under environment: never reaches the
		// process), and the only symptom is an upload that keeps failing at
		// the old limit. This line makes the effective value greppable in
		// `docker logs` instead of guessable.
		logger.Info("effective limits",
			"max_item_size", cfg.MaxItemSize,
			"max_web_request_size", cfg.Security.MaxWebRequestSize,
			"jex_max_import_bytes", cfg.JEX.MaxImportBytes)
		if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return srv.Shutdown(shutdownCtx)
}

// serveMetrics runs the Prometheus endpoint on its own listener so it is never
// exposed on the public app port.
func serveMetrics(ctx context.Context, cfg config.Config, met *metrics.Metrics, logger *slog.Logger) {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", met.Handler(cfg.Metrics.Token))
	srv, timeouts, err := newHTTPServer(cfg, cfg.Metrics.Listen, mux)
	if err != nil {
		logger.Error("metrics listener config invalid", "err", err)
		return
	}
	ln, err := listen(srv, timeouts.MaxConns)
	if err != nil {
		logger.Error("metrics listener failed", "err", err)
		return
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	logger.Info("metrics endpoint enabled", "addr", cfg.Metrics.Listen, "guarded", cfg.Metrics.Token != "")
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		logger.Error("metrics listener failed", "err", err)
	}
}

func cmdMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml")
	fs.Parse(args)

	// See openStore: the wizard's bootstrap file must be honored here too, or
	// `noplin migrate` migrates the wrong (default sqlite) database.
	cfg, err := resolveDBConfig(*cfgPath)
	if err != nil {
		return err
	}
	d, err := db.Open(cfg)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Migrate(context.Background()); err != nil {
		return err
	}
	fmt.Println("migrations applied")
	return nil
}
