package main

import (
	"context"
	"flag"
	"fmt"
	"os"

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

// cmdImport loads a JEX tar archive into one user's account. Every item id
// in the archive is remapped, so importing is always additive/safe to
// repeat.
func cmdImport(args []string) error {
	fs := flag.NewFlagSet("import", flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml")
	email := fs.String("email", "", "account to import into")
	file := fs.String("file", "-", `input .jex path, or "-" for stdin`)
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

	in := os.Stdin
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}

	stats, err := jex.Import(ctx, service.NewItems(st, 0), st, u, in)
	if stats != nil {
		fmt.Fprintf(os.Stderr, "imported into %s: %d folders, %d notes, %d resources (%d blobs), %d tags, %d note_tags\n",
			u.Email, stats.Folders, stats.Notes, stats.Resources, stats.Blobs, stats.Tags, stats.NoteTags)
		for _, s := range stats.Skipped {
			fmt.Fprintln(os.Stderr, "skipped:", s)
		}
	}
	return err
}
