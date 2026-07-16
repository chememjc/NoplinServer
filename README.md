# Noplin Server

Noplin Server is a clean-room, MIT-licensed reimplementation of the
[Joplin](https://joplinapp.org/) Server sync protocol, written in Go. It is a
single static binary that lets Joplin desktop, mobile, and CLI clients sync
against your own server, with a built-in web UI, JEX import/export, and an
automatic backup scheduler.

- **Single static binary.** No runtime dependencies, no interpreter, no
  container required.
- **SQLite storage, blobs in the database.** All notes, notebooks, resources
  (attachments), tags, users, and sessions live in one `noplin.sqlite` file, so
  a backup is a single-file snapshot of *everything*.
- **First-class web UI.** Browse, create, edit, and delete notes and notebooks
  in the browser; manage users; take backups on demand. Edits made in the web
  UI sync to your other Joplin clients like any other client's changes.
- **JEX export/import** of a whole account from the command line.
- **Built-in backup scheduler** with retention and optional gzip.

For internal design and architecture, see [ARCHITECTURE.md](ARCHITECTURE.md).

## Compatibility

Noplin implements the **"Joplin Server" sync target (target type 9)** — the
same target you select in a Joplin client for a self-hosted Joplin Server. It
speaks the sync HTTP API under `/api` (sessions, items, batch items, delta,
locks, shares) and is verified against the official **`joplin` CLI 3.6.2** in
the integration test suite, which drives a real client against a throwaway
Noplin instance.

- **Clients:** Joplin desktop, mobile, and CLI. Point them at your Noplin URL
  with the "Joplin Server" sync target.
- **End-to-end encryption (E2EE):** supported as **passthrough**. Encrypted
  items sync through the server untouched; the server never holds your keys.
  (The web UI cannot render E2EE-encrypted notes — see [Web UI](#web-ui).)
- **Sync locks:** implemented (shared sync locks + exclusive locks). Modern
  Joplin 3.6.x clients ship with client-side locking disabled upstream, but
  older clients that acquire locks are fully supported.

The server advertises a Joplin Server compatibility version of `3.4.3` for the
`X-API-MIN-VERSION` handshake; clients requiring a newer server than that are
told to upgrade.

## Clean-room implementation & licensing

The official Joplin Server is distributed under a proprietary personal-use
licence. **Noplin shares no code with it.** It was written from a protocol
*behaviour* specification — the item serialization format was reverse-engineered
into a prose spec ([`testdata/FORMAT.md`](testdata/FORMAT.md), with independently
constructed fixtures) and the wire behaviour was verified against the official
client — with no source copied verbatim.

Noplin Server itself is released under the **MIT License** (see
[LICENSE](LICENSE)).

## Dependencies

- **Runtime: none.** Noplin is a statically linked binary (`CGO_ENABLED=0`,
  pure-Go SQLite driver). Copy it to a server and run it.
- **Build:** a Go toolchain. `go.mod` currently declares **Go 1.26**, so build
  with Go 1.26 or newer. This repo supports a *pinned local toolchain*: if
  `.toolchain/go` exists, the `Makefile` uses `.toolchain/go/bin/go`
  automatically; otherwise it falls back to the system `go` (which must be new
  enough). To use a system Go, just run `make build`. To use a specific Go
  binary without the local toolchain, pass it in: `make build GO=/path/to/go`.
- **Integration tests only:** `node`/`npm`, used to install the official
  `joplin` CLI as a test client.

## Build & install

The steps below install Noplin as a hardened systemd service behind nginx.
Adjust paths and the domain to taste.

### 1. Build the binary

```sh
# Development build -> ./noplin
make build

# Optimised, reproducible release build -> ./dist/noplin
make release
```

Both produce a static binary. `make release` adds `-trimpath` and strips debug
info (`-ldflags "-s -w"`).

### 2. Install the binary

```sh
sudo install -m 0755 dist/noplin /usr/local/bin/noplin
noplin version
```

### 3. Create a system user and directories

```sh
sudo useradd --system --home-dir /var/lib/noplin --shell /usr/sbin/nologin noplin
sudo mkdir -p /etc/noplin
```

(The systemd unit's `StateDirectory=noplin` creates and owns `/var/lib/noplin`
on first start, so you don't need to create it by hand.)

### 4. Write the configuration

```sh
sudo cp deploy/config.example.toml /etc/noplin/config.toml
sudo chown root:noplin /etc/noplin/config.toml
sudo chmod 0640 /etc/noplin/config.toml
```

Edit `/etc/noplin/config.toml` and set at least:

```toml
listen   = "127.0.0.1:22300"
base_url = "https://notes.example.com"   # your public URL
data_dir = "/var/lib/noplin"
```

`base_url` **must** match the public URL nginx serves (see step 6).

### 5. Install the systemd service

```sh
sudo cp deploy/noplin.service /etc/systemd/system/noplin.service
sudo systemctl daemon-reload
sudo systemctl enable --now noplin
sudo systemctl status noplin
journalctl -u noplin -f          # follow logs
```

The unit runs as the `noplin` user with extensive sandboxing (read-only root
filesystem, dropped capabilities, syscall filtering, no new privileges — see
[deploy/noplin.service](deploy/noplin.service) and
[Security notes](#security-notes)).

### 6. Set up the TLS reverse proxy

```sh
sudo cp deploy/nginx-noplin.conf /etc/nginx/sites-available/noplin
sudo ln -s /etc/nginx/sites-available/noplin /etc/nginx/sites-enabled/noplin
# edit server_name + ssl_certificate paths in the file
sudo nginx -t && sudo systemctl reload nginx
```

The example config terminates TLS, redirects HTTP→HTTPS, sets
`client_max_body_size 300M`, and forwards `Host` / `X-Real-IP` /
`X-Forwarded-For` / `X-Forwarded-Proto` to the backend. Keep
`client_max_body_size` at or above `max_request_size` in `config.toml`.

### 7. Create your first user

```sh
sudo -u noplin NOPLIN_PASSWORD='choose-a-strong-password' \
  noplin user add --config /etc/noplin/config.toml \
  --email you@example.com --admin
```

You can now log in to the web UI at `https://notes.example.com` and point your
Joplin clients at the same URL.

## Configuration

Configuration is a TOML file passed with `--config`. Every option can be
overridden by an environment variable; the override wins over the file. The
naming rule is `NOPLIN_<KEY>` for top-level keys and `NOPLIN_<SECTION>_<KEY>`
for keys inside a `[section]` (uppercase, `_`-joined). A fully commented
template is in [deploy/config.example.toml](deploy/config.example.toml).

The database file is always `<data_dir>/noplin.sqlite`.

| Option | Env override | Default | Meaning |
| --- | --- | --- | --- |
| `listen` | `NOPLIN_LISTEN` | `127.0.0.1:22300` | Bind address. Keep on loopback behind a proxy. |
| `base_url` | `NOPLIN_BASE_URL` | `http://127.0.0.1:22300` | Public URL; must match the proxy. Used for links and web CSRF/origin checks. Must be absolute http(s). |
| `env` | `NOPLIN_ENV` | `prod` | `prod` or `dev`. `dev` exposes `POST /api/debug`. |
| `data_dir` | `NOPLIN_DATA_DIR` | `./data` | State directory; holds `noplin.sqlite` and (by default) backups. |
| `log_level` | `NOPLIN_LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error`. |
| `max_item_size` | `NOPLIN_MAX_ITEM_SIZE` | `0` | Per-item byte cap, `0` = unlimited. Note: currently enforced from the per-user account field, not this global value (see below). |
| `max_request_size` | `NOPLIN_MAX_REQUEST_SIZE` | `262144000` (250 MiB) | Max HTTP request body size. Must be positive. |
| `session_ttl_hours` | `NOPLIN_SESSION_TTL_HOURS` | `12` | Session lifetime (API + web). Must be positive. |
| `lock_ttl_seconds` | `NOPLIN_LOCK_TTL_SECONDS` | `180` | Sync-lock TTL. Must be positive. |
| `delta_limit` | `NOPLIN_DELTA_LIMIT` | `200` | Max changes per delta page. Must be positive. |
| `change_ttl_days` | `NOPLIN_CHANGE_TTL_DAYS` | `180` | Change-log retention in days. Must be positive. |
| `[web] enabled` | `NOPLIN_WEB_ENABLED` | `true` | Serve the web UI; when false only `/api` is served. |
| `[web] secure_cookies` | `NOPLIN_WEB_SECURE_COOKIES` | `true` | Set `Secure` on cookies. Keep true behind TLS. |
| `[backup] enabled` | `NOPLIN_BACKUP_ENABLED` | `true` | Enable the periodic backup scheduler. |
| `[backup] interval` | `NOPLIN_BACKUP_INTERVAL` | `24h` | Go duration between snapshots; must be positive. |
| `[backup] dir` | `NOPLIN_BACKUP_DIR` | `<data_dir>/backups` | Snapshot directory. |
| `[backup] retain` | `NOPLIN_BACKUP_RETAIN` | `14` | Snapshots to keep; must be positive. |
| `[backup] gzip` | `NOPLIN_BACKUP_GZIP` | `true` | Gzip-compress snapshots. |

> Note on `max_item_size`: the option is parsed and validated, but the effective
> per-item size limit is currently read from each user's account record
> (`model.User.MaxItemSize`), not from this global config field. The field is
> retained for forward-compatibility.

## Usage

Run `noplin` with no arguments (or `noplin -h`) for a command summary, and
`noplin <command> -h` for a command's flags (except `user`, whose flags are on
its subcommands, e.g. `noplin user add -h`).

```
noplin serve   --config <file>            Run the server
noplin migrate --config <file>            Apply database migrations and exit
noplin user    <add|list|enable|disable|reset-password> [flags]
noplin backup  --config <file> [--dir <dir>] [--no-gzip]
noplin export  --config <file> --email <user> --file <out.jex|->
noplin import  --config <file> --email <user> --file <in.jex|->
noplin version                            Print version
```

`serve` applies any pending database migrations automatically on start, so
`migrate` is only needed if you want to migrate without starting the server.

### serve

```sh
noplin serve --config /etc/noplin/config.toml
```

Starts the HTTP server (sync API + web UI), the backup scheduler (if enabled),
and the hourly retention sweep. Shuts down gracefully on SIGINT/SIGTERM.

### migrate

```sh
noplin migrate --config /etc/noplin/config.toml
```

### user

The `user` command manages accounts. The `--config` flag is required (it points
to the database). Passwords are read from `--password` or, if omitted, the
`NOPLIN_PASSWORD` environment variable (preferred, to keep secrets out of the
process list and shell history).

```sh
# Add a user (interactive-safe: pass the password via the environment)
NOPLIN_PASSWORD='s3cret' noplin user add \
  --config /etc/noplin/config.toml \
  --email alice@example.com --name "Alice" --admin

# List users (id, email, role, enabled/disabled)
noplin user list --config /etc/noplin/config.toml

# Disable / re-enable an account
noplin user disable --config /etc/noplin/config.toml --email alice@example.com
noplin user enable  --config /etc/noplin/config.toml --email alice@example.com

# Reset a password
NOPLIN_PASSWORD='new-secret' noplin user reset-password \
  --config /etc/noplin/config.toml --email alice@example.com
```

`--admin` applies to `add` only and grants access to the web UI's admin pages
(user management, backups).

### backup

```sh
# Take one snapshot now, using config.toml's backup settings
noplin backup --config /etc/noplin/config.toml

# Override the destination directory and force an uncompressed snapshot
noplin backup --config /etc/noplin/config.toml --dir /mnt/usb/noplin --no-gzip
```

Prints the path of the snapshot it wrote. This is the same logic the scheduler
runs, exposed for cron or manual use. See [Backups](#backups).

### export / import (JEX)

Export or import a whole account as a Joplin `.jex` archive. Both take
`--config` and `--email`, and `--file` (use `-` for stdin/stdout).

```sh
# Export alice's account to a file (or stdout with -)
noplin export --config /etc/noplin/config.toml \
  --email alice@example.com --file alice.jex

# Import a .jex into an account. Every item id is remapped on import, so it is
# always additive and safe to repeat (it never overwrites existing items).
noplin import --config /etc/noplin/config.toml \
  --email alice@example.com --file alice.jex
```

Import reports counts of folders, notes, resources/blobs, tags, and note-tags,
plus anything skipped. (JEX export/import is currently CLI-only; a web-based
version is noted under [Future directions](#future-directions).)

### version

```sh
noplin version
```

### Connecting a Joplin client

In the Joplin desktop, mobile, or CLI client, set the synchronisation target and
credentials:

- **Synchronisation target:** `Joplin Server`
- **URL:** `https://notes.example.com` (your `base_url`)
- **Email** and **Password:** the account you created with `noplin user add`

Then sync as usual.

## Web UI

When `[web] enabled` is true, Noplin serves a server-rendered web UI at `/`
(the sync API stays under `/api`). It is a **first-class Joplin client**: every
note/notebook change goes through the same write path as the sync API, records
change-log rows, and therefore propagates to your desktop/mobile clients on
their next sync.

The UI lets you:

- Browse notebooks and notes, and read rendered Markdown.
- Create, edit (with a Markdown editor), and delete notes.
- Create notebooks.
- **Admin only:** manage users (create, enable/disable, reset password) and
  run a backup on demand ("backup now").

Sessions use secure, HttpOnly cookies with CSRF protection and a
Content-Security-Policy; login is rate-limited.

**E2EE caveat:** because the server never holds your encryption keys, notes
created with Joplin's end-to-end encryption are stored encrypted and the web UI
**cannot decrypt or render them**. To use the web UI as an editor, keep E2EE
off for that account.

## Backups

Noplin's backups are single-file SQLite snapshots taken with `VACUUM INTO`
(safe to run while the server is live). Because all data — **users, notes,
notebooks, tags, resources/attachment blobs, and sessions — lives in the one
`noplin.sqlite` database**, a single snapshot is a complete backup of the entire
server. There are no separate blob files to back up.

### Automatic snapshots

Configured under `[backup]` (see [Configuration](#configuration)). With the
defaults, the running server writes one snapshot per 24h to
`<data_dir>/backups`, keeps the newest 14, and gzips them. Snapshots are named
`noplin-<UTC-timestamp>.sqlite` (or `.sqlite.gz`).

### Manual snapshot

```sh
noplin backup --config /etc/noplin/config.toml
```

Admins can also trigger one from the web UI's backup page.

### Restore procedure

A restore is just putting a snapshot back in place of the live database:

```sh
# 1. Stop the service so nothing is writing to the database.
sudo systemctl stop noplin

# 2. If the snapshot is gzipped, decompress it first.
gunzip -k /var/lib/noplin/backups/noplin-20260716-030000.sqlite.gz

# 3. Replace the live database (back up the current one first if you like).
sudo -u noplin cp /var/lib/noplin/backups/noplin-20260716-030000.sqlite \
  /var/lib/noplin/noplin.sqlite

# 4. Start the service again.
sudo systemctl start noplin
```

Make sure the restored `noplin.sqlite` is owned by the `noplin` user. Remove any
stale `noplin.sqlite-wal` / `noplin.sqlite-shm` files if present before starting.

## Testing

```sh
make test          # unit tests (go test ./...)
make race          # unit tests with the race detector
make lint          # go vet + gofmt check
make integration   # end-to-end tests against the real joplin CLI
```

`make integration` installs the official `joplin` CLI (3.6.2) under
`integration/` via npm, builds the server binary once, and drives the CLI as a
real sync client against a **throwaway** Noplin instance in a temp directory. It
requires `node`/`npm`. The harness only touches `t.TempDir()` and the
`integration/` directory — it never reads or writes an existing Joplin profile
or install on your machine.

## Security notes

- **Passwords** are hashed with **bcrypt** (cost 12); plaintext is never stored.
- **Sessions** are opaque tokens with a configurable TTL (`session_ttl_hours`,
  default 12h) for both API and web, swept hourly.
- **Rate limiting:** login endpoints are per-IP rate limited (fixed window),
  using `X-Real-IP`/`X-Forwarded-For` from the reverse proxy.
- **CSRF & headers:** the web UI enforces CSRF tokens and same-origin
  Origin/Referer checks on state-changing requests, and sends
  `Content-Security-Policy`, `X-Content-Type-Options: nosniff`, and
  `X-Frame-Options: DENY`. Session cookies are HttpOnly and (with
  `secure_cookies`) Secure.
- **Request limits:** request bodies are capped at `max_request_size`.
- **systemd hardening:** the provided unit runs as an unprivileged user with
  `NoNewPrivileges`, `ProtectSystem=strict`, dropped capabilities, a syscall
  allowlist, and W^X memory. See [deploy/noplin.service](deploy/noplin.service).
- **Always run behind TLS.** Bind Noplin to loopback and terminate TLS in a
  reverse proxy (see [deploy/nginx-noplin.conf](deploy/nginx-noplin.conf)); keep
  `secure_cookies = true`.

## Future directions

These are recognised gaps / planned work, several of which have deliberate seams
in the code:

- **Notebook sharing between users and note publishing.** The `/api/shares` and
  `/api/share_users` endpoints exist and return empty collections (so clients
  that probe them on login behave correctly), but sharing/publishing is not yet
  implemented.
- **Additional storage backends (MySQL/MariaDB, PostgreSQL).** Persistence is
  behind the `store.Store` interface (SQLite in `internal/store/sqlite`); that
  interface is the seam an alternative backend would implement.
- **Browser-side E2EE.** So the web UI can work with end-to-end-encrypted
  accounts instead of requiring E2EE off.
- **Delta-with-items (`jopItem`) optimization.** The delta response
  deliberately omits `jopItem` today, so clients fetch changed items
  individually; including it would let clients skip per-item fetches.
- **Web-based JEX export/import.** Export/import is currently CLI-only; exposing
  it in the web UI is planned.

## License

MIT — see [LICENSE](LICENSE).
