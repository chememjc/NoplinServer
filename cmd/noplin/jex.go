package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"curtisanalytical.com/noplin/internal/jex"
	"curtisanalytical.com/noplin/internal/service"
)

// cmdExport writes one user's data as a JEX tar archive.
func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml")
	email := fs.String("email", "", "account to export")
	file := fs.String("file", "-", `output .jex path, or "-" for stdout`)
	fs.Parse(args)

	if *email == "" {
		return fmt.Errorf("--email is required")
	}

	st, err := openStore(*cfgPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	u, err := st.Read().UserByEmail(ctx, *email)
	if err != nil {
		return err
	}
	if u == nil {
		return fmt.Errorf("no user with email %q", *email)
	}

	out := os.Stdout
	if *file != "-" {
		f, err := os.Create(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		out = f
	}

	warnings, err := jex.Export(ctx, st.Read(), u.ID, out)
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "warning:", w)
	}
	if err != nil {
		return err
	}
	if *file != "-" {
		fmt.Fprintf(os.Stderr, "exported %s to %s\n", u.Email, *file)
	}
	return nil
}

// cmdImport loads a JEX tar archive into one user's account.
//
// Modes:
//
//	additive (default) — remap every id (safe to repeat)
//	overwrite          — wipe owned data first, then preserve archive ids
//	merge-newest       — on id collision keep larger updated_time (tie: archive)
//	backup-wins        — on id collision always take the archive
//	local-wins         — on id collision keep the server copy
//
// Overwrite requires --confirm matching the account email.
func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml")
	email := fs.String("email", "", "account to import into")
	file := fs.String("file", "-", `input .jex path, or "-" for stdin`)
	modeStr := fs.String("mode", "additive", "additive|overwrite|merge-newest|backup-wins|local-wins")
	confirm := fs.String("confirm", "", "for overwrite: must equal --email")
	fs.Parse(args)

	if *email == "" {
		return fmt.Errorf("--email is required")
	}
	mode, err := jex.ParseMode(*modeStr)
	if err != nil {
		return err
	}
	if mode == jex.ModeOverwrite {
		if !strings.EqualFold(strings.TrimSpace(*confirm), strings.TrimSpace(*email)) {
			return fmt.Errorf("overwrite requires --confirm matching --email (typed confirmation)")
		}
	}

	st, err := openStore(*cfgPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()

	u, err := st.Read().UserByEmail(ctx, *email)
	if err != nil {
		return err
	}
	if u == nil {
		return fmt.Errorf("no user with email %q", *email)
	}

	in := os.Stdin
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}

	items := service.NewItems(st, 0)
	shares := service.NewShares(st)
	shares.SetItems(items)
	if mode == jex.ModeOverwrite {
		ad := service.NewAccountData(st, items, shares)
		wstats, werr := ad.WipeOwnedData(ctx, u)
		if werr != nil {
			return fmt.Errorf("wipe before overwrite: %w", werr)
		}
		fmt.Fprintf(os.Stderr, "wiped %s: %d items, %d shares, %d memberships left\n",
			u.Email, wstats.ItemsDeleted, wstats.SharesDeleted, wstats.MembershipsLeft)
	}

	stats, err := jex.ImportWithMode(ctx, items, st, u, in, mode)
	if stats != nil {
		fmt.Fprintf(os.Stderr, "imported into %s (%s): %d folders, %d notes, %d resources (%d blobs), %d tags, %d note_tags, %d updated, %d kept local\n",
			u.Email, mode, stats.Folders, stats.Notes, stats.Resources, stats.Blobs, stats.Tags, stats.NoteTags, stats.Updated, stats.KeptLocal)
		for _, s := range stats.Skipped {
			fmt.Fprintln(os.Stderr, "skipped:", s)
		}
	}
	return err
}
