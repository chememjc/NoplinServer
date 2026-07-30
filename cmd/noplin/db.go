package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

// cmdDB dispatches the "db" subcommands: init, status and copy.
func cmdDB(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: noplin db <init|status|copy> --config <file>")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "init":
		return cmdDBInit(rest)
	case "status":
		return cmdDBStatus(rest)
	case "copy":
		return cmdDBCopy(rest)
	default:
		return fmt.Errorf("unknown db subcommand %q (want init|status|copy)", sub)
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

// cmdDBCopy migrates all data from the configured database into a target
// database of any supported engine: it migrates the target to the current
// schema, streams every table across with values preserved exactly (including
// the change-log counters client sync cursors point at), fixes up the
// target's sequences, and verifies row counts. The source is never written.
func cmdDBCopy(args []string) error {
	fs := flag.NewFlagSet("db copy", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml (optional; defaults apply)")
	toDriver := fs.String("to-driver", "", "target driver: sqlite|postgres|mysql (required)")
	toDSN := fs.String("to-dsn", "", "target DSN; for sqlite the target database file path (required)")
	toPassword := fs.String("to-password", "", "target database password (postgres/mysql)")
	toPasswordFile := fs.String("to-password-file", "", "file holding the target database password")
	force := fs.Bool("force", false, "wipe a non-empty target instead of refusing")
	dryRun := fs.Bool("dry-run", false, "show what would be copied and exit without writing")
	batchRows := fs.Int("batch-rows", 500, "rows per insert batch")
	updateBootstrap := fs.Bool("update-bootstrap", false, "rewrite the setup-wizard bootstrap file to point at the target")
	yes := fs.Bool("yes", false, "skip the confirmation prompt")
	fs.Parse(args)

	switch *toDriver {
	case "sqlite", "postgres", "mysql":
	case "":
		return fmt.Errorf("--to-driver is required (sqlite|postgres|mysql)")
	default:
		return fmt.Errorf("--to-driver must be sqlite|postgres|mysql, got %q", *toDriver)
	}
	if *toDSN == "" {
		return fmt.Errorf("--to-dsn is required (for sqlite: the target database file path)")
	}
	if *toPassword != "" && *toPasswordFile != "" {
		return fmt.Errorf("--to-password and --to-password-file are mutually exclusive")
	}
	if *toDriver == "sqlite" && (*toPassword != "" || *toPasswordFile != "") {
		return fmt.Errorf("sqlite targets take no password")
	}

	cfg, err := resolveDBConfig(*cfgPath)
	if err != nil {
		return err
	}
	srcDriver := cfg.DB.Driver
	if srcDriver == "" {
		srcDriver = "sqlite"
	}

	// Best-effort guard against copying a database onto itself.
	if srcDriver == *toDriver {
		if *toDriver == "sqlite" {
			sp, _ := filepath.Abs(cfg.DBPath())
			tp, _ := filepath.Abs(*toDSN)
			if sp == tp {
				return fmt.Errorf("target is the source database (%s)", sp)
			}
		} else if cfg.DB.DSN == *toDSN {
			return fmt.Errorf("target DSN equals the source DSN")
		}
	}

	src, err := db.Open(cfg)
	if err != nil {
		return fmt.Errorf("open source: %w", err)
	}
	defer src.Close()

	var dst *db.DB
	var targetDesc string
	if *toDriver == "sqlite" {
		targetDesc = *toDSN
		dst, err = db.OpenSQLite(*toDSN)
	} else {
		targetDesc = *toDSN
		tdb := config.DBConfig{
			Driver: *toDriver, DSN: *toDSN,
			Password: *toPassword, PasswordFile: *toPasswordFile,
			MaxConns: 8,
		}
		if w := db.InsecureTransportWarning(tdb); w != "" {
			fmt.Fprintln(os.Stderr, "warning:", w)
		}
		dst, err = db.Open(config.Config{DB: tdb})
	}
	if err != nil {
		return fmt.Errorf("open target: %w", err)
	}
	defer dst.Close()

	ctx := context.Background()

	if *dryRun {
		fmt.Printf("source: %s, schema version %d\n", src.Dialect.Name(), schemaVersion(src))
		pending, err := dst.Pending(ctx)
		if err != nil {
			return err
		}
		fmt.Printf("target: %s (%s), %d migrations to apply\n", dst.Dialect.Name(), targetDesc, len(pending))
		fmt.Printf("%-22s %10s\n", "table", "rows")
		for _, tbl := range db.CopyTableNames() {
			var n int64
			if err := src.Reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+tbl).Scan(&n); err != nil {
				return err
			}
			fmt.Printf("%-22s %10d\n", tbl, n)
		}
		fmt.Println("dry run: nothing copied")
		return nil
	}

	if !*yes {
		fmt.Printf("Copy all data from %s to %s (%s)?\nExisting rows on the target will be deleted. [y/N] ",
			src.Dialect.Name(), dst.Dialect.Name(), targetDesc)
		sc := bufio.NewScanner(os.Stdin)
		sc.Scan()
		switch strings.ToLower(strings.TrimSpace(sc.Text())) {
		case "y", "yes":
		default:
			return fmt.Errorf("aborted")
		}
	}

	if err := dst.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate target: %w", err)
	}
	counts, err := db.Copy(ctx, src, dst, db.CopyOptions{
		BatchRows: *batchRows,
		Force:     *force,
		Log:       func(format string, args ...any) { fmt.Printf(format+"\n", args...) },
	})
	if err != nil {
		return err
	}

	fmt.Printf("\n%-22s %10s %10s\n", "table", "source", "target")
	for _, c := range counts {
		fmt.Printf("%-22s %10d %10d\n", c.Table, c.Source, c.Target)
	}
	fmt.Println("\ncopy complete; row counts verified")

	// A leftover wizard bootstrap would silently point the server back at the
	// old database on the next boot — rewrite it on request, warn loudly
	// otherwise.
	bsPath := cfg.BootstrapPath()
	if _, statErr := os.Stat(bsPath); statErr == nil {
		if *updateBootstrap {
			if *toDriver == "sqlite" {
				sp, _ := filepath.Abs(cfg.DBPath())
				tp, _ := filepath.Abs(*toDSN)
				if sp != tp {
					return fmt.Errorf("--update-bootstrap: a sqlite server database must live at %s (data_dir/noplin.sqlite); copy to that path or move the file there", cfg.DBPath())
				}
			}
			key, err := twofa.ResolveKey(cfg.SecretKey, cfg.DataDir)
			if err != nil {
				return err
			}
			b := setup.Bootstrap{Driver: *toDriver, DSN: *toDSN}
			if *toDriver == "sqlite" {
				b.DSN = "" // sqlite ignores the DSN; the file lives at data_dir/noplin.sqlite
			}
			if err := setup.Save(bsPath, key, b); err != nil {
				return fmt.Errorf("update bootstrap: %w", err)
			}
			fmt.Printf("updated %s to point at the %s target\n", bsPath, *toDriver)
		} else {
			fmt.Printf("\nWARNING: %s exists and still points at the old database.\n"+
				"It overrides [db] config on every boot. Re-run with --update-bootstrap,\n"+
				"or delete it, or the server will keep using the old database.\n", bsPath)
		}
	} else if *updateBootstrap {
		return fmt.Errorf("--update-bootstrap: no bootstrap file at %s", bsPath)
	}

	fmt.Println("\nnext steps:")
	switch *toDriver {
	case "sqlite":
		fmt.Println("  - set [db] driver = \"sqlite\" (and clear dsn) in the config, or NOPLIN_DB_DRIVER=sqlite")
		sp, _ := filepath.Abs(cfg.DBPath())
		tp, _ := filepath.Abs(*toDSN)
		if sp != tp {
			fmt.Printf("  - the server only opens %s; move the copied file there\n", cfg.DBPath())
		}
		fmt.Println("  - re-enable the built-in backup scheduler if it was disabled ([backup] / NOPLIN_BACKUP_ENABLED)")
	default:
		fmt.Printf("  - set [db] driver = %q and dsn in the config, or NOPLIN_DB_DRIVER/NOPLIN_DB_DSN\n", *toDriver)
		fmt.Println("  - supply the password via [db] password_file / NOPLIN_DB_PASSWORD_FILE")
		fmt.Println("  - disable the built-in backup scheduler ([backup] enabled = false); it is SQLite-only")
	}
	fmt.Println("  - verify with: noplin db status")
	return nil
}

// schemaVersion returns the highest applied migration version, or 0.
func schemaVersion(d *db.DB) int {
	var v int
	_ = d.Reader.QueryRowContext(context.Background(),
		"SELECT COALESCE(MAX(version), 0) FROM schema_migrations").Scan(&v)
	return v
}
