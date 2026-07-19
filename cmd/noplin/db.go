package main

import (
	"context"
	"flag"
	"fmt"
	"time"

	"curtisanalytical.com/noplin/internal/config"
	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/setup"
	"curtisanalytical.com/noplin/internal/twofa"
)

// resolveDBConfig loads the config and overlays the encrypted bootstrap file
// (written by the first-run setup wizard) when present, so the CLI targets the
// same database the server does.
func resolveDBConfig(cfgPath string) (config.Config, error) {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return cfg, err
	}
	key, err := twofa.ResolveKey(cfg.SecretKey, cfg.DataDir)
	if err != nil {
		return cfg, err
	}
	if b, ok, err := setup.Load(cfg.BootstrapPath(), key); err != nil {
		return cfg, err
	} else if ok {
		cfg = setup.Apply(cfg, b)
	}
	return cfg, nil
}

// cmdDB dispatches the "db" subcommands: init and status.
func cmdDB(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: noplin db <init|status> --config <file>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "init":
		return cmdDBInit(rest)
	case "status":
		return cmdDBStatus(rest)
	default:
		return fmt.Errorf("unknown db subcommand %q (want init|status)", sub)
	}
}

func cmdDBInit(args []string) error {
	fs := flag.NewFlagSet("db init", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml (optional; defaults apply)")
	fs.Parse(args)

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
	fmt.Printf("database initialized (%s), schema version %d\n", d.Dialect.Name(), schemaVersion(d))
	return nil
}

func cmdDBStatus(args []string) error {
	fs := flag.NewFlagSet("db status", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml (optional; defaults apply)")
	fs.Parse(args)

	cfg, err := resolveDBConfig(*cfgPath)
	if err != nil {
		return err
	}
	d, err := db.Open(cfg)
	if err != nil {
		return err
	}
	defer d.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	reachable := d.Reader.PingContext(ctx) == nil
	latency := time.Since(start)

	fmt.Printf("driver:         %s\n", d.Dialect.Name())
	fmt.Printf("reachable:      %t\n", reachable)
	if reachable {
		fmt.Printf("ping latency:   %s\n", latency.Round(time.Millisecond))
		fmt.Printf("schema version: %d\n", schemaVersion(d))
		for _, tbl := range []string{"users", "items", "sessions", "changes", "shares", "audit_log", "settings"} {
			var n int64
			if err := d.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err == nil {
				fmt.Printf("  %-12s %d\n", tbl, n)
			}
		}
	}
	return nil
}

// schemaVersion returns the highest applied migration version, or 0.
func schemaVersion(d *db.DB) int {
	var v int
	_ = d.Reader.QueryRowContext(context.Background(),
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v)
	return v
}
