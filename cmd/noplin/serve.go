package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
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
	"curtisanalytical.com/noplin/internal/backup"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/metrics"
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

func newLogger(level string) *slog.Logger {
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
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: l}))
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
	logger.Warn(fmt.Sprintf("Setup token: %s — open %s/setup?token=%s", token, baseURL, token),
		"token_file", cfg.SetupTokenPath())
	srv := &http.Server{Addr: cfg.Listen, Handler: wz.Handler(), ReadHeaderTimeout: 15 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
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
	logger := newLogger(cfg.LogLevel)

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
	// "backup now" action; nil when backups are disabled.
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
	if cfg.Backup.Enabled && backupIsSQLite {
		interval, err := cfg.BackupInterval()
		if err != nil {
			return err
		}
		opts := backup.Options{Dir: cfg.Backup.Dir, Retain: cfg.Backup.Retain, Gzip: cfg.Backup.Gzip}
		runner := backup.NewRunner(func(ctx context.Context) (string, error) {
			path, err := backup.Run(ctx, d.Reader, opts)
			met.BackupResult(time.Now(), err == nil)
			return path, err
		})
		backupNow = func(ctx context.Context) (string, error) {
			if err := runner.Do(ctx); err != nil {
				return "", err
			}
			return runner.Status().LastPath, nil
		}
		go backup.Schedule(ctx, logger, interval, runner.Do)
		logger.Info("backup schedule enabled", "interval", interval, "dir", cfg.Backup.Dir, "retain", cfg.Backup.Retain)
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

		// Email sender (nil-safe: disabled config yields ErrDisabled on send;
		// web reports email features unconfigured when SMTP is off).
		var mailer email.Sender
		if cfg.SMTP.Enabled {
			mailer = email.NewSender(cfg.SMTP)
			logger.Info("smtp enabled", "host", cfg.SMTP.Host, "tls_mode", cfg.SMTP.TLSMode)
		}

		webH := web.NewHandler(cfg, st, auth, items, shares, twoFA, mailer, set, auditLog, logger, backupNow)
		webH.SetDBHandle(d)
		webH.SetMetrics(met)
		root.Handle("/", webH)
		logger.Info("web ui enabled", "twofa", cfg.TwoFA.Enabled)
	} else {
		root.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		})
	}

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           root,
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("noplin server listening", "addr", cfg.Listen, "version", version, "db", dbDescription(cfg))
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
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
	srv := &http.Server{Addr: cfg.Metrics.Listen, Handler: mux, ReadHeaderTimeout: 15 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()
	logger.Info("metrics endpoint enabled", "addr", cfg.Metrics.Listen, "guarded", cfg.Metrics.Token != "")
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		logger.Error("metrics listener failed", "err", err)
	}
}

func cmdMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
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
