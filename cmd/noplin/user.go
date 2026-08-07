package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"curtisanalytical.com/noplin/internal/db"
	"curtisanalytical.com/noplin/internal/model"
	"curtisanalytical.com/noplin/internal/service"
	"curtisanalytical.com/noplin/internal/store"
	"curtisanalytical.com/noplin/internal/store/sqldb"
	"curtisanalytical.com/noplin/internal/web"
)

const bcryptCost = 12

// openStore is the shared CLI database entry point (user, jex import/export).
// It goes through resolveDBConfig, not config.Load: when the first-run wizard
// configured an external database, the driver/DSN live in the encrypted
// bootstrap file, and a plain Load would silently fall back to the default
// sqlite path — creating and operating on an empty database instead.
func openStore(cfgPath string) (store.Store, error) {
	cfg, err := resolveDBConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	d, err := db.Open(cfg)
	if err != nil {
		return nil, err
	}
	if err := d.Migrate(context.Background()); err != nil {
		d.Close()
		return nil, err
	}
	return sqldb.New(d), nil
}

// readPassword returns --password, else $NOPLIN_PASSWORD, else errors.
func readPassword(flagVal string) (string, error) {
	pw := flagVal
	if pw == "" {
		pw = os.Getenv("NOPLIN_PASSWORD")
	}
	if pw == "" {
		return "", fmt.Errorf("provide a password via --password or the NOPLIN_PASSWORD environment variable")
	}
	// Same floor the web paths enforce. The CLI can create admin accounts, and
	// that password is a single factor for the sync API by design, so it must
	// not be exempt from the minimum.
	if len(pw) < web.MinPasswordLen {
		return "", fmt.Errorf("password must be at least %d characters", web.MinPasswordLen)
	}
	return pw, nil
}

func cmdUser(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: noplin user <add|list|enable|disable|reset-password|wipe-data> [flags]")
	}
	sub, rest := args[0], args[1:]

	fs := flag.NewFlagSet("user "+sub, flag.ExitOnError)
	cfgPath := fs.String("config", "", "path to config.toml")
	email := fs.String("email", "", "user email")
	password := fs.String("password", "", "password (or set NOPLIN_PASSWORD)")
	fullName := fs.String("name", "", "full name")
	admin := fs.Bool("admin", false, "grant admin privileges (add only)")
	confirm := fs.String("confirm", "", "for wipe-data: must equal --email")
	fs.Parse(rest)

	st, err := openStore(*cfgPath)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().UnixMilli()

	requireEmail := func() error {
		if *email == "" {
			return fmt.Errorf("--email is required")
		}
		return nil
	}
	findUser := func(q store.Q) (*model.User, error) {
		u, err := q.UserByEmail(ctx, *email)
		if err != nil {
			return nil, err
		}
		if u == nil {
			return nil, fmt.Errorf("no user with email %q", *email)
		}
		return u, nil
	}

	switch sub {
	case "add":
		if err := requireEmail(); err != nil {
			return err
		}
		pw, err := readPassword(*password)
		if err != nil {
			return err
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
		if err != nil {
			return err
		}
		u := &model.User{
			ID: model.NewID(), Email: *email, PasswordHash: string(hash),
			FullName: *fullName, IsAdmin: *admin, Enabled: true,
			CreatedTime: now, UpdatedTime: now,
		}
		err = st.WriteTx(ctx, func(q store.Q) error { return q.CreateUser(ctx, u) })
		if err == store.ErrDuplicate {
			return fmt.Errorf("a user with email %q already exists", *email)
		}
		if err != nil {
			return err
		}
		fmt.Printf("created user %s (%s)\n", u.Email, u.ID)
		return nil

	case "list":
		users, err := st.Read().ListUsers(ctx)
		if err != nil {
			return err
		}
		if len(users) == 0 {
			fmt.Println("no users")
			return nil
		}
		for _, u := range users {
			state := "enabled"
			if !u.Enabled {
				state = "disabled"
			}
			role := "user"
			if u.IsAdmin {
				role = "admin"
			}
			fmt.Printf("%s  %-30s  %-5s  %s\n", u.ID, u.Email, role, state)
		}
		return nil

	case "enable", "disable":
		if err := requireEmail(); err != nil {
			return err
		}
		return st.WriteTx(ctx, func(q store.Q) error {
			u, err := findUser(q)
			if err != nil {
				return err
			}
			u.Enabled = sub == "enable"
			u.UpdatedTime = now
			if err := q.UpdateUser(ctx, u); err != nil {
				return err
			}
			if !u.Enabled {
				if err := q.DeleteSessionsByUser(ctx, u.ID); err != nil {
					return err
				}
			}
			fmt.Printf("%s %sd\n", u.Email, sub)
			return nil
		})

	case "reset-password":
		if err := requireEmail(); err != nil {
			return err
		}
		pw, err := readPassword(*password)
		if err != nil {
			return err
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcryptCost)
		if err != nil {
			return err
		}
		return st.WriteTx(ctx, func(q store.Q) error {
			u, err := findUser(q)
			if err != nil {
				return err
			}
			u.PasswordHash = string(hash)
			u.UpdatedTime = now
			if err := q.UpdateUser(ctx, u); err != nil {
				return err
			}
			// This is the documented break-glass path, so it must also cut
			// off any session an attacker already holds.
			if err := q.DeleteSessionsByUser(ctx, u.ID); err != nil {
				return err
			}
			fmt.Printf("password reset for %s (all sessions revoked)\n", u.Email)
			return nil
		})

	case "wipe-data":
		// Destructive: remove all owned Joplin items and shares; keep the
		// account row, password, 2FA and sessions.
		if err := requireEmail(); err != nil {
			return err
		}
		if !strings.EqualFold(strings.TrimSpace(*confirm), strings.TrimSpace(*email)) {
			return fmt.Errorf("wipe-data requires --confirm matching --email")
		}
		u, err := st.Read().UserByEmail(ctx, *email)
		if err != nil {
			return err
		}
		if u == nil {
			return fmt.Errorf("no user with email %q", *email)
		}
		items := service.NewItems(st, 0)
		shares := service.NewShares(st)
		shares.SetItems(items)
		stats, err := service.NewAccountData(st, items, shares).WipeOwnedData(ctx, u)
		if err != nil {
			return err
		}
		fmt.Printf("wiped data for %s: %d items, %d shares deleted, %d memberships left\n",
			u.Email, stats.ItemsDeleted, stats.SharesDeleted, stats.MembershipsLeft)
		return nil

	default:
		return fmt.Errorf("unknown user subcommand %q", sub)
	}
}
