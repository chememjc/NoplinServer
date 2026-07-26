package main

import (
	"context"
	"flag"
	"fmt"

	"curtisanalytical.com/noplin/internal/backup"
	"curtisanalytical.com/noplin/internal/db"
)

// cmdBackup takes a single on-demand snapshot of the configured database
// and prunes old snapshots, then exits. It's the same logic the "serve"
// background job runs on a schedule, exposed for cron/manual use.
func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml (optional; defaults apply)")
	dirOverride := fs.String("dir", "", "override the backup directory (default: config backup.dir)")
	noGzip := fs.Bool("no-gzip", false, "write an uncompressed .sqlite snapshot even if config enables gzip")
	fs.Parse(args)

	// resolveDBConfig, not config.Load: with a wizard-configured external
	// database a plain Load resolves to the default sqlite driver, and this
	// command would then create, migrate and snapshot an *empty* database —
	// producing a full retention window of useless backups that only reveal
	// themselves at restore time.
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
		return fmt.Errorf("migrate: %w", err)
	}

	opts := backup.Options{
		Dir:    cfg.Backup.Dir,
		Retain: cfg.Backup.Retain,
		Gzip:   cfg.Backup.Gzip,
	}
	if *dirOverride != "" {
		opts.Dir = *dirOverride
	}
	if *noGzip {
		opts.Gzip = false
	}

	path, err := backup.Run(context.Background(), d.Reader, opts)
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}
