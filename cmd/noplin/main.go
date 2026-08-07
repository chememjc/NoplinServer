// Command noplin is the Noplin Server binary: a Joplin-compatible sync
// server with a web UI and built-in database backups.
package main

import (
	"fmt"
	"os"
)

// version is stamped at build time via -ldflags "-X main.version=..."; this
// default applies to a plain `go build` with no stamp (from-source runs).
var version = "v1.0.3"

const usage = `Noplin Server - Joplin-compatible sync server

Usage:
  noplin serve   --config <file>            Run the server
  noplin migrate --config <file>            Apply database migrations and exit
  noplin db      <init|status|copy> --config <file>
                                            Initialize, inspect or copy the database
                                            (copy: migrate all data to another backend)
  noplin user    <add|list|enable|disable|reset-password|wipe-data> [flags]
                                            Manage user accounts
  noplin backup  --config <file> [--dir <dir>] [--no-gzip]
                                            Take a snapshot and prune old ones
  noplin export  --config <file> --email <user> --file <out.jex|->
                                            Export an account as a JEX archive
  noplin import  --config <file> --email <user> --file <in.jex|->
                 [--mode additive|overwrite|merge-newest|backup-wins|local-wins]
                 [--confirm <email>]        Import a JEX archive into an account
  noplin version                            Print version

Run "noplin <command> -h" for command flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		err = cmdServe(os.Args[2:])
	case "migrate":
		err = cmdMigrate(os.Args[2:])
	case "db":
		err = cmdDB(os.Args[2:])
	case "user":
		err = cmdUser(os.Args[2:])
	case "backup":
		err = cmdBackup(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "import":
		err = cmdImport(os.Args[2:])
	case "version":
		fmt.Println("noplin " + version)
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", os.Args[1], usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
