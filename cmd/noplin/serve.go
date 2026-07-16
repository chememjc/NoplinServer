package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"curtisanalytical.com/noplin/internal/api"
	"curtisanalytical.com/noplin/internal/backup"
	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store/sqlite"
)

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

	d, err := db.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Migrate(context.Background()); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	st := sqlite.New(d)
	defer st.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.Backup.Enabled {
		interval, err := cfg.BackupInterval()
		if err != nil {
			return err
		}
		opts := backup.Options{Dir: cfg.Backup.Dir, Retain: cfg.Backup.Retain, Gzip: cfg.Backup.Gzip}
		runner := backup.NewRunner(func(ctx context.Context) (string, error) {
			return backup.Run(ctx, d.Writer, opts)
		})
		go backup.Schedule(ctx, logger, interval, runner.Do)
		logger.Info("backup schedule enabled", "interval", interval, "dir", cfg.Backup.Dir, "retain", cfg.Backup.Retain)
	}

	retention := service.NewRetention(st, cfg.ChangeTTL(), cfg.SessionTTL(), logger)
	go retention.Schedule(ctx, time.Hour)

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           api.New(cfg, st, logger, version),
		ReadHeaderTimeout: 15 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("noplin server listening", "addr", cfg.Listen, "version", version, "db", cfg.DBPath())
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
	d, err := db.Open(cfg.DBPath())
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
