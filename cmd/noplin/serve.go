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
	"syscall"
	"time"

	"curtisanalytical.com/noplin/internal/api"
	"curtisanalytical.com/noplin/internal/backup"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/email"
	"curtisanalytical.com/noplin/internal/service"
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

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml (optional; defaults apply)")
	fs.Parse(args)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	logger := newLogger(cfg.LogLevel)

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

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// backupNow doubles as the scheduler's job and the web UI's
	// "backup now" action; nil when backups are disabled.
	var backupNow func(context.Context) (string, error)
	if cfg.Backup.Enabled {
		interval, err := cfg.BackupInterval()
		if err != nil {
			return err
		}
		opts := backup.Options{Dir: cfg.Backup.Dir, Retain: cfg.Backup.Retain, Gzip: cfg.Backup.Gzip}
		runner := backup.NewRunner(func(ctx context.Context) (string, error) {
			return backup.Run(ctx, d.Reader, opts)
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
	go shareSync.Schedule(ctx)
	logger.Info("share reconciler enabled")

	// /api/* is the Joplin sync protocol; everything else is the web UI
	// (when enabled).
	root := http.NewServeMux()
	root.Handle("/api/", api.New(cfg, st, logger, version, shareSync.Nudge()))
	if cfg.Web.Enabled {
		auth := service.NewAuth(st, cfg.SessionTTL())
		items := service.NewItems(st, cfg.MaxItemSize)
		items.SetShareSyncNudge(shareSync.Nudge())
		shares := service.NewShares(st)

		// 2FA: derive the server encryption key and build the manager/service.
		key, err := twofa.ResolveKey(cfg.SecretKey, cfg.DataDir)
		if err != nil {
			return fmt.Errorf("twofa key: %w", err)
		}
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

		root.Handle("/", web.New(cfg, st, auth, items, shares, twoFA, mailer, logger, backupNow))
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
