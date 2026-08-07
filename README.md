# Noplin Server

I really like Joplin for taking notes, but the restrictive selfhosted Joplin Server 
license annoyed me, so I created this.  Additionally, it adds support for
viewing and editing notes from the web browser.  I did my best to make it
as secure as possible, but at the end of the day it is something that I just threw
together over the course of a couple of days.  Feel free to use or adapt it
in any way you would like fully under a MIT do-whatever-you-want license.

Noplin Server is a clean-room, MIT-licensed reimplementation of the
[Joplin](https://joplinapp.org/) Server sync protocol, written in Go. It is a
single static binary that lets Joplin desktop, mobile, and CLI clients sync
against your own server, with a built-in web UI, JEX import/export, an
automatic backup scheduler, folder sharing and note publishing, browser-side
end-to-end encryption, TOTP two-factor authentication, and an admin platform
(runtime settings, quotas, metrics, audit log).

- **Single static binary.** No runtime dependencies, no interpreter, no
  container required.
- **Choice of database.** SQLite (default, single file, zero setup),
  PostgreSQL, or MySQL/MariaDB — see [Multi-database
  support](#multi-database-support). With SQLite, all notes, notebooks,
  resources (attachments), tags, users, and sessions live in one
  `noplin.sqlite` file, so a backup is a single-file snapshot of *everything*.
- **Web UI.** Browse, create, edit, and delete notes and notebooks
  in the browser (including delete an entire notebook subtree and move a note
  between notebooks); manage users; take backups on demand. Edits made in the web
  UI sync to your other Joplin clients like any other client's changes.
- **Live-preview Markdown editor.** A first-party, CodeMirror-based editor
  (no EasyMDE, no CDN) renders headings, links, tables, code and LaTeX math
  inline as you type, Obsidian-style — a block reveals its raw Markdown only
  while your cursor is on it. Works with JavaScript off too, via a plain
  textarea. See [Web UI](#web-ui).
- **Server-rendered LaTeX math and syntax highlighting.** Notes display math
  (`$...$`, `$$...$$`, `\begin{env}`) as sanitized MathML and code blocks with
  highlight.js-equivalent classes — rendered entirely server-side, so both the
  authenticated note view and the public share page need no script-src
  relaxation at all. See [Math and syntax highlighting](#math-and-syntax-highlighting).
- **Custom branding.** Replace "Noplin" with your own product name and upload
  a logo/favicon from the admin Settings page — both flow through to the UI,
  the public share page footer, and outbound email. See
  [Branding](#branding).
- **Sharing & publishing.** Share a notebook with another user (read-write or
  server-enforced read-only, changeable afterwards), share a single note
  person-to-person (web-only), or publish a note to a public link with an
  optional (owner-revealable, sealed-at-rest) password and expiry — optionally
  letting folder recipients publish, or letting anyone with the link edit the
  note. Pause and later resume any share without deleting it or losing its
  settings. Email a public link to a list of addresses. See [Sharing &
  publishing](#sharing--publishing).
- **Configurable reading width.** An admin sets a default maximum note text
  width and may let each user override it. See [Admin dashboard](#admin-dashboard).
- **Browser-side end-to-end encryption.** The web UI can view and edit
  E2EE-encrypted notes without the server ever seeing your keys or plaintext.
  See [Browser E2EE](#browser-e2ee).
- **TOTP two-factor authentication.** Per-user self-enroll with recovery
  codes, optional admin-required enrollment; the sync API itself stays
  2FA-free (2FA gates the web UI login only). See
  [Two-factor authentication](#two-factor-authentication-2fa).
- **Admin platform.** Live-toggleable feature settings, per-user storage
  quotas, a Prometheus metrics endpoint on its own listener, an audit log, and
  a web-based JEX import — plus a first-run setup wizard for external
  databases. See [Admin dashboard](#admin-dashboard) and
  [Metrics](#metrics).
- **JEX export/import** of a whole account from the command line, plus
  self-service import *and* export from the web UI — including a browser-side
  decrypted export for E2EE accounts that assembles the archive entirely in
  your browser, so the server stays key-blind. Import modes support additive
  (remap ids), overwrite (wipe then restore ids), merge by newest
  `updated_time`, or archive/local wins on conflicts; a typed-confirm wipe
  removes all owned notes and shares without deleting the account. See [Web JEX
  import/export](#web-jex-importexport).
- **Built-in backup scheduler** with a runtime-editable schedule, retention
  and optional gzip.
- **Faster sync (delta-with-items).** The sync change feed can inline each
  changed item's content, so an up-to-date client skips the per-item content
  downloads a plain delta would require. On by default, with an admin kill
  switch. See [Sync performance](#sync-performance).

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
- **End-to-end encryption (E2EE):** supported as **passthrough** at the
  protocol level — encrypted items sync through the server untouched, and the
  server never holds your keys. The **web UI** can now additionally decrypt
  and re-encrypt E2EE notes entirely in the browser (see
  [Browser E2EE](#browser-e2ee)); the server itself remains permanently
  key-blind.
- **Sync locks:** implemented (shared sync locks + exclusive locks). Modern
  Joplin 3.6.x clients ship with client-side locking disabled upstream, but
  older clients that acquire locks are fully supported.
- **Sharing:** folder shares (read-write or server-enforced read-only) and
  public note publishing, both usable from the web UI and the `/api/shares` /
  `/api/share_users` sync-protocol endpoints — see
  [Sharing & publishing](#sharing--publishing).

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

- **Runtime: none, for the default SQLite backend.** Noplin is a statically
  linked binary (`CGO_ENABLED=0`, pure-Go SQLite driver
  `modernc.org/sqlite`). Copy it to a server and run it. Choosing PostgreSQL
  or MySQL/MariaDB requires a running instance of that database server (see
  [Multi-database support](#multi-database-support)); the binary still has no
  build-time C dependency — it uses the pure-Go `github.com/jackc/pgx/v5` and
  `github.com/go-sql-driver/mysql` drivers.
- **Build:** a Go toolchain. `go.mod` currently declares **Go 1.26**, so build
  with Go 1.26 or newer. This repo supports a *pinned local toolchain*: if
  `.toolchain/go` exists, the `Makefile` uses `.toolchain/go/bin/go`
  automatically; otherwise it falls back to the system `go` (which must be new
  enough). To use a system Go, just run `make build`. To use a specific Go
  binary without the local toolchain, pass it in: `make build GO=/path/to/go`.
- **Integration tests only:** `node`/`npm`, used to install the official
  `joplin` CLI as a test client, and also used (optionally) to run the browser
  crypto/format conformance suites — E2EE decrypt (`make test-e2ee`), RSA/PPK
  share-key sealing (`make test-rsa`), the delta-with-items `jopItem` builder
  (`make test-jopitem`), and the browser decrypted JEX export
  (`make test-export-js`) — against real Joplin fixtures and, where relevant,
  the real `@joplin/lib`/`node-rsa`/`joplin` CLI as oracles. All of them no-op
  if `node` isn't installed.
- **PostgreSQL/MySQL conformance tests only:** `docker`, used by `make test-pg`
  / `make test-mysql` to spin up a throwaway `postgres:16` / `mariadb:11`
  container. Both targets no-op if `docker` isn't installed, so `make test`
  doesn't require it.
- **Rebuilding the editor bundle only:** `node`/`npm`, used by `make editor`
  to rebuild `internal/web/static/vendor/noplin-editor/noplin-editor.min.js`
  (a CodeMirror 6 bundle, esbuild) from `tools/noplin-editor`. The committed
  bundle is authoritative and already embedded via `go:embed`, so `make build`
  and the running server never need node for this — only touch `make editor`
  if you're changing the editor's source.

## Build & install

The steps below install Noplin as a hardened systemd service behind nginx.
Adjust paths and the domain to taste.

> **Docker instead?** The same binary also ships as a hardened container image
> (distroless or alpine, SQLite/PostgreSQL/MySQL via docker compose, secret-file
> credential handling, same nginx front end) — see [DOCKER.md](DOCKER.md) for
> that install path.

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

`base_url` **must** match the public URL nginx serves (see step 6). By
default the server uses a local SQLite file under `data_dir`; to use
PostgreSQL or MySQL/MariaDB instead, see [Multi-database
support](#multi-database-support) (either set `[db]` directly, or leave `dsn`
empty and let the first-run setup wizard collect it interactively on first
start).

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

With the default `[db] driver = "sqlite"`, the database file is always
`<data_dir>/noplin.sqlite`. With PostgreSQL/MySQL, `[db] dsn` points at the
external server instead — see [Multi-database
support](#multi-database-support).

Eight of the settings below (the `[features]` block — publishing, folder
sharing, web JEX import, web JEX export, and delta-with-items — plus
`metrics.enabled`, `twofa.enabled`, and `quota.default_max_total_size`) are
only *defaults*: an admin can override each one live from the web UI's [admin
dashboard](#admin-dashboard), and a stored override wins over the config
default without a restart. The `[smtp]` section is different: it is a
one-time *seed* — copied into the database on the first boot where no SMTP
setting has ever been stored, after which the admin settings page is
authoritative, edits apply live, and config-file changes are ignored (see
[Email / SMTP](#email--smtp)). `[backup] enabled` and `interval` follow the
same default-until-overridden pattern as the feature flags: they apply until
an admin saves a schedule on `/admin/backup`, after which the stored schedule
wins (see [Backups](#backups)). Everything else is fixed at process start.

| Option | Env override | Default | Meaning |
| --- | --- | --- | --- |
| `listen` | `NOPLIN_LISTEN` | `127.0.0.1:22300` | Bind address. Keep on loopback behind a proxy. |
| `base_url` | `NOPLIN_BASE_URL` | `http://127.0.0.1:22300` | Public URL; must match the proxy. Used for links and web CSRF/origin checks. Must be absolute http(s). |
| `env` | `NOPLIN_ENV` | `prod` | `prod` or `dev`. `dev` exposes `POST /api/debug`. |
| `data_dir` | `NOPLIN_DATA_DIR` | `./data` | State directory; holds `noplin.sqlite` (sqlite driver), the generated `secret.key`, the encrypted setup-wizard `bootstrap.json.enc`, and (by default) backups. |
| `log_level` | `NOPLIN_LOG_LEVEL` | `info` | `debug` \| `info` \| `warn` \| `error`. |
| `max_item_size` | `NOPLIN_MAX_ITEM_SIZE` | `0` | Global per-item byte cap, `0` = unlimited. A per-user limit on the account record, when set, overrides it. |
| `max_request_size` | `NOPLIN_MAX_REQUEST_SIZE` | `262144000` (250 MiB) | Max HTTP request body size for the `/api` sync protocol. Must be positive. |
| `session_ttl_hours` | `NOPLIN_SESSION_TTL_HOURS` | `12` | Session lifetime (API + web). Must be positive. |
| `lock_ttl_seconds` | `NOPLIN_LOCK_TTL_SECONDS` | `180` | Sync-lock TTL. Must be positive. |
| `delta_limit` | `NOPLIN_DELTA_LIMIT` | `200` | Max changes per delta page. Must be positive. |
| `delta_max_response_bytes` | `NOPLIN_DELTA_MAX_RESPONSE_BYTES` | `4194304` (4 MiB) | Per-page byte budget for the inlined item content when [delta-with-items](#sync-performance) is on; an over-budget page is truncated in memory and the client paginates. Must be positive. No effect when delta-with-items is off. |
| `change_ttl_days` | `NOPLIN_CHANGE_TTL_DAYS` | `180` | Change-log retention in days. Must be positive. |
| `secret_key` | `NOPLIN_SECRET_KEY` | *(empty)* | Seeds the server key that encrypts TOTP secrets at rest and the setup wizard's `bootstrap.json.enc`. Empty = a random key is generated once and persisted to `<data_dir>/secret.key` (mode 0600); a non-empty value is SHA-256-stretched into the same 32-byte key deterministically, which lets you fix the key across redeploys/restores instead of relying on the generated file. Keep it secret; losing it makes stored TOTP secrets and the bootstrap file undecryptable. |
| `[web] enabled` | `NOPLIN_WEB_ENABLED` | `true` | Serve the web UI; when false only `/api` is served. |
| `[web] secure_cookies` | `NOPLIN_WEB_SECURE_COOKIES` | `true` | Set `Secure` on cookies. Keep true behind TLS; required (`true`) when `env = "prod"`. |
| `[backup] enabled` | `NOPLIN_BACKUP_ENABLED` | `true` | **Default** for the scheduled-backups toggle; applies until an admin saves a schedule on `/admin/backup`, after which the database value wins. **SQLite only** — see [Backups](#backups). |
| `[backup] interval` | `NOPLIN_BACKUP_INTERVAL` | `24h` | **Default** snapshot interval (Go duration; must be positive). Like `enabled`, overridden once an admin saves a runtime schedule. |
| `[backup] dir` | `NOPLIN_BACKUP_DIR` | `<data_dir>/backups` | Snapshot directory. |
| `[backup] retain` | `NOPLIN_BACKUP_RETAIN` | `14` | Snapshots to keep; must be positive. |
| `[backup] gzip` | `NOPLIN_BACKUP_GZIP` | `true` | Gzip-compress snapshots. |
| `[db] driver` | `NOPLIN_DB_DRIVER` | `sqlite` | `sqlite` \| `postgres` \| `mysql`. See [Multi-database support](#multi-database-support). |
| `[db] dsn` | `NOPLIN_DB_DSN` | *(empty)* | Connection string, required for `postgres`/`mysql` (ignored for `sqlite`). An empty DSN with a non-sqlite driver triggers the first-run [setup wizard](#the-first-run-setup-wizard) instead of failing at boot. Keep the password **out** of an env-passed DSN — supply it via `password_file` (below) and use a password-less DSN instead. |
| `[db] password` | `NOPLIN_DB_PASSWORD` | *(empty)* | Postgres/MySQL password, supplied separately from the DSN (overrides any password embedded there; no escaping/URL-encoding needed). Mutually exclusive with `password_file`; rejected for `sqlite`. |
| `[db] password_file` | `NOPLIN_DB_PASSWORD_FILE` | *(empty)* | Path to a file holding the password (trailing newlines trimmed) — the recommended form for containers/secrets (e.g. `/run/secrets/db_password`, see [DOCKER.md](DOCKER.md)). Read at every startup, so rotating the file takes effect on restart. Mutually exclusive with `password`; rejected for `sqlite`. |
| `[db] max_conns` | `NOPLIN_DB_MAX_CONNS` | `20` | Connection pool size for `postgres`/`mysql` (ignored for `sqlite`, which always uses a fixed 1-writer/8-reader pool pair). Must be positive when a non-sqlite driver has a non-empty DSN. |
| `[twofa] enabled` | `NOPLIN_TWOFA_ENABLED` | `true` | Admin-level "allow 2FA" switch (enrollment is still opt-in per user unless an admin sets `totp_required` on the account). See [Two-factor authentication](#two-factor-authentication-2fa). |
| `[twofa] issuer` | `NOPLIN_TWOFA_ISSUER` | *(empty)* | Issuer label shown in authenticator apps. Empty = the `base_url` host (e.g. `notes.example.com`), falling back to `"Noplin"` if `base_url` doesn't parse. |
| `[smtp] enabled` | `NOPLIN_SMTP_ENABLED` | `false` | Enable outbound email (password-reset links, folder-share and single-note-share notifications, new-user invites, and published-link mails). See [Email / SMTP](#email--smtp). |
| `[smtp] host` | `NOPLIN_SMTP_HOST` | *(empty)* | SMTP server hostname. Required when `smtp.enabled`. |
| `[smtp] port` | `NOPLIN_SMTP_PORT` | `587` | SMTP server port. Required positive when `smtp.enabled`. |
| `[smtp] username` | `NOPLIN_SMTP_USERNAME` | *(empty)* | SMTP auth username (optional; unauthenticated relays leave this empty). |
| `[smtp] password` | `NOPLIN_SMTP_PASSWORD` | *(empty)* | SMTP auth password. |
| `[smtp] from` | `NOPLIN_SMTP_FROM` | *(empty)* | `From:` header value, e.g. `"Noplin <noplin@example.com>"`. Required when `smtp.enabled`. |
| `[smtp] tls_mode` | `NOPLIN_SMTP_TLS_MODE` | `starttls` | `starttls` (upgrade cleartext to TLS if the server offers it; typically port 587) \| `tls` (implicit/full TLS from connect; typically port 465) \| `none` (cleartext; only for a trusted local relay). |
| `[features] publishing` | `NOPLIN_FEATURES_PUBLISHING` | `true` | Config default for note publishing. Overridable live in the admin dashboard. |
| `[features] folder_sharing` | `NOPLIN_FEATURES_FOLDER_SHARING` | `true` | Config default for folder sharing. Overridable live. |
| `[features] web_jex_import` | `NOPLIN_FEATURES_WEB_JEX_IMPORT` | `true` | Config default for the web UI's `/import` page. Overridable live. |
| `[features] web_jex_export` | `NOPLIN_FEATURES_WEB_JEX_EXPORT` | `true` | Config default for the web UI's `/export` page (server-streamed and browser-decrypted JEX export). Overridable live. |
| `[features] delta_with_items` | `NOPLIN_FEATURES_DELTA_WITH_ITEMS` | `true` | Config default for [delta-with-items](#sync-performance) (inlining item content in the sync change feed). Overridable live as `feature.delta_with_items` — the admin kill switch. |
| `[metrics] enabled` | `NOPLIN_METRICS_ENABLED` | `false` | Config default for serving `GET /metrics`. Overridable live. See [Metrics](#metrics). |
| `[metrics] listen` | `NOPLIN_METRICS_LISTEN` | `127.0.0.1:9101` | Bind address for the **separate** metrics listener — never served on the main app port. |
| `[metrics] token` | `NOPLIN_METRICS_TOKEN` | *(empty)* | Optional bearer token; when set, `/metrics` requires `Authorization: Bearer <token>`. |
| `[quota] default_max_total_size` | `NOPLIN_QUOTA_DEFAULT_MAX_TOTAL_SIZE` | `0` | Global default per-user storage quota in owner-charged bytes, `0` = unlimited. A user's own quota (set from the admin dashboard) overrides this. Overridable live as `quota.default_max_total_size`. |
| `[setup] require_wizard` | `NOPLIN_SETUP_REQUIRE_WIZARD` | `false` | Force the first-run setup wizard even when a usable database is already configured. Normally the wizard triggers only for a non-sqlite driver with an empty DSN and no bootstrap file yet. |
| `[security] trusted_proxies` | *(none — TOML only)* | `[]` | CIDR allowlist of reverse proxies whose `X-Real-IP`/`X-Forwarded-For` are honored. See [Security notes](#security-notes). |
| `[security] trusted_proxy_count` | `NOPLIN_SECURITY_TRUSTED_PROXY_COUNT` | `0` | Alternative to `trusted_proxies`: trust proxy headers unconditionally and read the client IP as the entry `N` hops from the right of `X-Forwarded-For`. Use one mode or the other, not both. |
| `[security] login_max_attempts` | `NOPLIN_SECURITY_LOGIN_MAX_ATTEMPTS` | `20` | Per-client-IP login attempts allowed per window (API `/api/sessions` and web `/login`). Must be positive. |
| `[security] login_window` | `NOPLIN_SECURITY_LOGIN_WINDOW` | `15m` | Go duration for the login rate-limit window. Must be a positive duration. |
| `[security] max_web_request_size` | `NOPLIN_SECURITY_MAX_WEB_REQUEST_SIZE` | `4194304` (4 MiB) | Max HTTP request body size for web UI (non-`/api`, non-`/import`) requests. Must be positive. |
| `[jex] max_import_bytes` | `NOPLIN_JEX_MAX_IMPORT_BYTES` | `104857600` (100 MiB) | Max upload size for the web UI's `/import` (JEX) page. Must be positive. |

## Multi-database support

Noplin supports three database backends behind a common dialect layer
(`internal/store/dialect`, `internal/store/sqldb`): **SQLite** (the default),
**PostgreSQL**, and **MySQL/MariaDB**. All three run the identical Go service
and store code; a `Dialect` implementation renders the handful of
backend-specific SQL fragments (placeholder syntax, upsert syntax, empty-blob
literal, row locking) and classifies driver errors, so choosing a backend is
purely a `[db]` config change — no code changes, no data-model differences a
client or the sync protocol can observe.

An existing server can move between any two backends with full fidelity
(including client sync cursors) via `noplin db copy` — see
[dbmigration.md](dbmigration.md) for runbooks covering every direction, for
both the systemd and Docker installs.

### Choosing a backend

- **SQLite** (`driver = "sqlite"`, the default): zero setup. The database is
  a single file at `<data_dir>/noplin.sqlite`, opened as a 1-writer/8-reader
  connection-pool pair in WAL mode. Best for a single small-to-medium
  instance; backups are a plain file copy (`VACUUM INTO`, see
  [Backups](#backups)).
- **PostgreSQL** (`driver = "postgres"`): a true multi-writer server, one
  shared connection pool sized by `db.max_conns`. Good for larger instances,
  external HA/replication, or when you already run Postgres for other
  services.
- **MySQL/MariaDB** (`driver = "mysql"`): same multi-writer model as
  Postgres.

### DSN formats

```toml
[db]
driver = "postgres"
dsn    = "postgres://noplin:s3cret@127.0.0.1:5432/noplin?sslmode=disable"
max_conns = 20
```

```toml
[db]
driver = "mysql"
dsn    = "noplin:s3cret@tcp(127.0.0.1:3306)/noplin?parseTime=false&collation=utf8mb4_bin"
max_conns = 20
```

**The MySQL DSN must include `parseTime=false&collation=utf8mb4_bin`.**
Noplin validates this at startup and refuses to open the database otherwise
(`db: mysql dsn must not set parseTime=true …` / `db: mysql dsn collation must
be utf8mb4_bin, got …`):

- **`parseTime=false`** — Noplin reads every `*_time` column as an `int64`
  unix-millisecond value, never as a `time.Time`. `parseTime=true` would make
  the driver decode timestamp-typed columns into `time.Time` and break these
  scans.
- **`collation=utf8mb4_bin`** — Noplin stores ids and content hashes as
  case-sensitive text. A case-insensitive connection-level collation (MySQL's
  usual default, `utf8mb4_general_ci` or `utf8mb4_0900_ai_ci`) would silently
  make those comparisons case-insensitive, corrupting equality lookups. (The
  one deliberate exception is `users.email`, which the MySQL schema declares
  with its own `COLLATE utf8mb4_general_ci` so email lookups stay
  case-insensitive like the SQLite/Postgres backends — see
  [ARCHITECTURE.md](ARCHITECTURE.md).)

If the DSN's collation is unset, Noplin defaults it to `utf8mb4_bin` for you;
if it's set to anything else, startup fails with a clear error rather than
silently running with the wrong semantics.

### Passing the password separately

The DSN doesn't have to carry the password. `db.password_file` (or
`db.password`) supplies it out-of-band and Noplin injects it at open time using
the driver's own DSN machinery — no URL-encoding or escaping to get wrong, and
the DSN itself stops being a secret:

```toml
[db]
driver        = "postgres"
dsn           = "postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable"
password_file = "/run/secrets/db_password"   # trailing newline is trimmed
```

The same works for `mysql` DSNs (`noplin@tcp(...)/noplin?...`). A password
configured this way overrides any password embedded in the DSN, and also
applies to DSNs entered through the [setup wizard](#the-first-run-setup-wizard)
and to CLI commands (`noplin db status`, `user add`, ...). This is how the
Docker compose variants ship credentials — see [DOCKER.md](DOCKER.md).

### `noplin db init` / `noplin db status`

```sh
# Apply migrations (idempotent — safe to run against an already-initialized DB).
noplin db init --config /etc/noplin/config.toml

# Show driver, reachability, ping latency, schema version, and row counts.
noplin db status --config /etc/noplin/config.toml
```

Example `db status` output:

```
driver:         sqlite
reachable:      true
ping latency:   0s
schema version: 4
  users        1
  items        12
  sessions     1
  changes      12
  shares       0
  audit_log    3
  settings     0
```

`db init`/`db status` (and every other `--config`-taking subcommand) first
overlay the encrypted setup-wizard bootstrap file (`<data_dir>/bootstrap.json.enc`,
if present) onto the loaded config, so the CLI always targets the same
database the running server does, even after a wizard-driven setup.

### The first-run setup wizard

If `[db] driver` is `postgres`/`mysql` and `dsn` is empty (or
`[setup] require_wizard = true`), `noplin serve` doesn't start the app at
all on first boot — it serves **only** a small setup wizard on `listen`
until you finish it:

1. Visit `http://<listen>/setup` (or through your reverse proxy).
2. Choose a driver, enter the DSN and pool size.
3. `POST /setup/test` pings the database without persisting anything, so you
   can fix a bad DSN before committing.
4. `POST /setup/create` runs migrations against the chosen database and saves
   the connection details to an **AES-256-GCM-encrypted** file,
   `<data_dir>/bootstrap.json.enc`, keyed by the same server key
   (`secret_key`/generated `<data_dir>/secret.key`) that encrypts TOTP
   secrets.

Once the bootstrap file exists, every future `noplin serve` (and every CLI
subcommand) loads it automatically and skips the wizard — the `[db]` values
in `config.toml` are only the *fallback* used before setup completes. The
wizard does **not** create your first admin user; run `noplin user add
--admin` afterward as usual.

### Conformance

Every backend runs the same store conformance suite
(`internal/store/storetest`) — 13 subtests (user/session/item CRUD, change
ordering, lock expiry, `WriteTx` rollback, sharing, 2FA columns, recovery
codes, password-reset tokens, settings, audit log, quota columns) plus,
for Postgres/MySQL, a `WriteTxRetriesOnTransientError` test proving `WriteTx`
retries up to 3 times on a transient serialization/deadlock error (SQLSTATE
`40001`/`40P01` for Postgres; error 1213/1205 for MySQL) before giving up.
Run it locally with Docker:

```sh
make test-pg      # spins up postgres:16 in Docker, runs the suite, tears down
make test-mysql    # spins up mariadb:11 in Docker, runs the suite, tears down
```

Both targets no-op (exit 0) if `docker` isn't installed.

**Caveat:** the built-in backup scheduler (`[backup]`, `noplin backup`, the
admin "backup now" button) uses SQLite's `VACUUM INTO` and only works with
the `sqlite` driver. On PostgreSQL/MySQL, set `backup.enabled = false` and use
your database's own backup tooling (`pg_dump`/`pg_basebackup`,
`mysqldump`/`mariabackup`) instead — see [Backups](#backups).

## Usage

Run `noplin` with no arguments (or `noplin -h`) for a command summary, and
`noplin <command> -h` for a command's flags — except `user` and `db`, whose
flags are on their subcommands (`noplin db` / `noplin user` alone, or `-h`
after them, just print a `usage: noplin db <init|status> ...`-style error, not
a flag summary); use e.g. `noplin user add -h` or run the subcommand itself
(`noplin db status --config ...`) to see its actual flags.

```
noplin serve   --config <file>            Run the server
noplin migrate --config <file>            Apply database migrations and exit
noplin db      <init|status> --config <file>
                                          Initialize or inspect the database
noplin user    <add|list|enable|disable|reset-password|wipe-data> [flags]
noplin backup  --config <file> [--dir <dir>] [--no-gzip]
noplin export  --config <file> --email <user> --file <out.jex|->
noplin import  --config <file> --email <user> --file <in.jex|->
               [--mode additive|overwrite|merge-newest|backup-wins|local-wins]
               [--confirm <email>]
noplin version                            Print version
```

`serve` applies any pending database migrations automatically on start, so
`migrate`/`db init` are only needed if you want to migrate without starting
the server (e.g. as a separate deploy step, or to provision a fresh
PostgreSQL/MySQL database ahead of time).

### serve

```sh
noplin serve --config /etc/noplin/config.toml
```

Starts the HTTP server (sync API + web UI), the backup scheduler (when the
driver is sqlite), the hourly retention sweep, and the share
reconciler. Also starts a second listener on `metrics.listen` when metrics
are enabled (see [Metrics](#metrics)). If `[db] driver` is `postgres`/`mysql`
with no DSN configured yet, `serve` runs the [setup
wizard](#the-first-run-setup-wizard) first and only starts the real server
once it completes. Shuts down gracefully on SIGINT/SIGTERM.

### migrate

```sh
noplin migrate --config /etc/noplin/config.toml
```

### db

```sh
noplin db init   --config /etc/noplin/config.toml   # apply migrations, print schema version
noplin db status --config /etc/noplin/config.toml   # driver, reachability, schema version, row counts

# Migrate all data to a different backend (full fidelity, incl. sync cursors)
noplin db copy   --config /etc/noplin/config.toml \
  --to-driver postgres --to-dsn "postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable" \
  --to-password-file /etc/noplin/db_password
```

See [Multi-database support](#multi-database-support) for details and sample
output, and [dbmigration.md](dbmigration.md) for complete backend-migration
runbooks (`db copy` flags, all six directions, systemd + Docker). `--config`
is optional on every subcommand (an empty/omitted config falls back to
defaults, i.e. the local SQLite file under `./data`).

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
plus anything skipped. `--email` lets an operator target *any* account.

**Web JEX import and export** are also available (self-service, scoped to
your *own* account): see [Web JEX import/export](#web-jex-importexport). The
CLI `export` here differs in that it can target *any* account (an operator
capability) and always exports the whole account.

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

- Browse notebooks and notes — a persistent sidebar with the full folder tree
  stays visible across the notebook list, note view, and note edit pages — and
  read rendered Markdown, including LaTeX math and syntax-highlighted code.
  See [Math and syntax highlighting](#math-and-syntax-highlighting).
- Create, edit (with a live-preview Markdown editor), and delete notes. See
  [Editor](#editor).
- Create notebooks.
- View and edit **E2EE-encrypted** notes, decrypted entirely in your browser
  — see [Browser E2EE](#browser-e2ee).
- Share a notebook with another user, and publish a note to a public link —
  see [Sharing & publishing](#sharing--publishing).
- Enroll in **TOTP two-factor authentication** from your account page — see
  [Two-factor authentication](#two-factor-authentication-2fa).
- Import a `.jex` archive into your own account, and export your notes to a
  `.jex` archive (choose a scope; E2EE accounts can decrypt in the browser) —
  see [Web JEX import/export](#web-jex-importexport).
- **Admin only:** manage users (create, enable/disable, reset password, set a
  per-user storage quota, reset/require 2FA), run a backup on demand and edit
  the backup schedule, toggle feature settings, inspect database health, and
  browse (and trim) the audit log — see [Admin dashboard](#admin-dashboard).

Sessions use secure, HttpOnly cookies with CSRF protection and a
Content-Security-Policy; login is rate-limited.

## Math and syntax highlighting

Notes support LaTeX math and highlighted code blocks, rendered without any
client-side script:

- **Math:** `$x^2$` (inline), `$$...$$` (display), and
  `\begin{env}...\end{env}` environments render as MathML, generated
  server-side by a goldmark extension (`internal/mathext`) on top of the
  `treeblood` LaTeX-to-MathML library. TreeBlood's raw output isn't safe to
  embed as-is, so Noplin re-serializes it through an element/attribute
  allowlist before it reaches a response, and falls back to the escaped TeX
  source (in a `.math-fallback` code span) for anything malformed or
  oversized — see [ARCHITECTURE.md](ARCHITECTURE.md) for the sanitizer and a
  stdout log-injection quirk in the TeX library that this closes off.
- **Syntax highlighting:** fenced code blocks are highlighted with
  [chroma](https://github.com/alecthomas/chroma) using CSS classes only, never
  inline styles, so it works under a strict Content-Security-Policy. The
  stylesheet is served at `GET /css/chroma.css` for the authenticated UI and
  inlined into the public share page, which has no `/static` dependency of
  its own.

Because both are pure server-rendered markup — no script, no external font,
no CSP relaxation needed — they render identically on the public,
unauthenticated share page, whose `default-src 'none'` policy is unchanged.

Notes rendered entirely client-side (E2EE notes after in-browser decryption,
and the live-preview [editor](#editor)) use a separate pipeline,
`internal/web/static/render.js` (`window.NoplinRender`): `marked` converts
Markdown to HTML with inert math placeholders, the result is sanitized, and
then [Temml](https://temml.org/) (vendored, MIT) and
[highlight.js](https://highlightjs.org/) (vendored, BSD-3-Clause) enhance the
math placeholders and code blocks in the live DOM. Both pipelines follow the
same delimiter rules, so a note looks the same whether the server or the
browser rendered it.

## Editor

The note editor is a first-party, [CodeMirror 6](https://codemirror.net/)
live-preview editor (`window.NoplinEditor`, built from `tools/noplin-editor`
— see [Dependencies](#dependencies)), replacing the third-party EasyMDE editor
used previously. Obsidian-style live preview: constructs — headings,
emphasis, links, images, tables, fenced code (highlighted), LaTeX math, and
task-list checkboxes — render fully while your cursor is elsewhere, and reveal
their raw Markdown source the moment the selection touches them. A
Joplin-style icon toolbar (hand-drawn SVG icons, no icon font — CSP-safe) and
Markdown list continuation round out the editing experience.

- **Progressive enhancement.** With JavaScript disabled, the note body is a
  plain `<textarea>` that still submits normally — the editor is a pure
  enhancement layer on top of it.
- **Unsaved-changes guard.** Leaving the page (or closing the tab) with
  unsaved edits prompts for confirmation; saving — including through the
  E2EE save path — disarms it.
- **E2EE notes** use the same editor client-side, after in-browser decryption.

The bundle is committed and embedded like any other static asset; rebuilding
it from source (`make editor`) is optional and never required to build or run
the server.

## Sharing & publishing

Two independent sharing mechanisms, both gated by live-toggleable feature
settings (`features.folder_sharing`, `features.publishing`) and both available
from the web UI and the sync-protocol `/api/shares` / `/api/share_users`
endpoints (so third-party Joplin-Server-aware tooling can drive them too):

### Folder shares

Share a whole notebook (must be a **root** folder — nested folders can't be
shared directly) with another Noplin user on the same server:

1. From the notebook's page, click **Share**. This creates a `Share` row
   (idempotent — sharing an already-shared folder returns the existing
   share).
2. **Invite** a recipient by email, choosing **read-write** or **read-only**
   access. When SMTP is configured the recipient also gets a notification
   email (see [Email / SMTP](#email--smtp)); the invite never fails if the
   email can't be sent.
3. The recipient sees the invitation under "Shared with you" on their
   `/notebooks` page and **accepts** or **rejects** it. Accepting grants them
   access to every note currently in the folder (and, going forward, every
   note added to it); rejecting or later **leaving** revokes it again.
4. The owner can **remove** a recipient, or **unshare** the whole folder,
   at any time.

**Sharing an E2EE-encrypted notebook seals its key in your browser.** If the
notebook is end-to-end encrypted, inviting a recipient also wraps the
folder's master key to that recipient's public key entirely client-side (the
server never sees the plaintext key). This requires JavaScript, a [secure
context](#browser-e2ee), and that the recipient already has E2EE keys — the
invite is blocked with a clear message otherwise (a server-side backstop also
refuses an encrypted-share invite that arrives without a sealed key). When the
recipient **accepts**, their browser unseals the folder key with their own
E2EE master password, re-encrypts it under that password, and installs it into
their account's sync metadata *before* accepting — so all their Joplin devices
(and the web note viewer) can read the shared notes. For invitations created
before a key was sealed (or if sealing was skipped), the owner sees a **Send
key** button next to that recipient to seal and deliver the key after the
fact.

> **Note:** the web UI can *use* existing E2EE keys but cannot **generate** a
> keypair. A recipient (or owner) who has never enabled encryption in a Joplin
> desktop/mobile/CLI client has no public key to seal to; they must run a
> Joplin client once to create their keys before an encrypted notebook can be
> shared with them.

**Read-only is server-enforced, not just hidden in the UI.** A read-only
recipient's attempt to save or delete a shared note — whether from the web UI
or a direct Joplin desktop/mobile/CLI sync — is rejected by the sync API
itself with **HTTP 403, `code: "isReadOnly"`**. This is proven by an
integration test that bypasses the web UI entirely and issues a raw
`PUT /api/items/...` as the read-only recipient.

Sharing status is visible at a glance: notebooks you've shared show a
`👥 Shared · N` badge with a recipient table (email, accept/reject/pending
status, read-write vs read-only); notebooks shared *with* you appear under
"Shared with you" with the same status badges and Accept/Reject/Leave
controls.

Newly shared notes don't appear in a recipient's account instantly — a
background reconciler (the "share sync" service) fans access out to
recipients within a few seconds, nudged immediately on every write to a
shared item rather than waiting for its periodic sweep. See
[ARCHITECTURE.md](ARCHITECTURE.md) for how it works.

**Recipient rights can be changed after the fact.** Each row in the
recipient table has a **Make read-only / Allow editing** toggle, enforced
server-side on the next write exactly like the at-invite setting.

**Recipient publishing is an opt-in.** By default only a notebook's owner can
publish its notes to public links. Ticking **recipients may publish notes**
(at share time, or later from the share panel) lets accepted recipients
publish the notebook's unencrypted notes too. A recipient-created link
belongs to that recipient, but the note's owner always sees it on the note's
sharing panel ("Published by …") and can remove it — and every way a
recipient's access ends (leaving, being removed, the share being deleted, the
opt-in being withdrawn) automatically tears their links down. As a backstop,
a recipient link also goes dark by itself the moment its publisher loses
access to the note.

### Sharing a single note

Besides whole notebooks, you can hand another account on the server just one
note: open the note's **Share with a person** panel, enter their email and
optionally tick **can edit**. The note appears in the recipient's web
interface immediately (no invite/accept step; they get a notification email
when SMTP is on) under a **Shared with me** entry in their sidebar, and it
links resources embedded in that note — nothing else of yours. The owner can
flip each person's access or remove them; recipients can remove themselves.

Single-note shares are deliberately **web-only**: they create none of the
sync-protocol artifacts (no access rows, no share stamps, no change-log
entries) and are filtered off every `/api/shares*` response, so Joplin
desktop/mobile/CLI clients never see them and cannot be confused by them.
Encrypted notes cannot be shared this way (the server cannot render them for
the recipient).

The sidebar surfaces sharing state through up to three **phantom notebooks**,
each shown only when it has something in it: **Shared with me** (notes others
shared with you), **Shared with others** (your notes you've shared with
someone), and **Published notes** (your notes with a public link). They are
web-UI views, not real notebooks, and never sync. The **Shared with others**
and **Published notes** views are now interactive tables with inline per-row
controls (see below); finer-grained controls — adding or removing people and
changing a recipient's access level — still live on the note's own page.

### Publishing a note

Any note can be published to a public, unauthenticated link:

1. From the note's page, click **Publish**. Optionally set a **password**
   and an **expiry** (never / 1 hour / 1 day / 7 days / 30 days).
2. The public URL is `<base_url>/shares/{id}` — share it with anyone; no
   Noplin account is required to view it.
3. **Unpublish** at any time to take the link down immediately.

The sidebar's **Published notes** view lists every published link with, per
row: the public URL, a **Valid until** column (the expiry, or *Never* /
*Expired*), the password state — a click-to-**reveal** link when a recoverable
password exists, or *set (not recorded)* for a link published from a sync
client (which never stored a recoverable password) — and an **Unpublish**
button.

A publish password set **from the web UI** is stored **sealed with the server
key** (AES-GCM, `enc:`-prefixed — the same at-rest sealing that protects the
SMTP password), so you can still reveal it later from the note's sharing panel
(owner-only) but it is never held as at-rest cleartext. Any legacy row written
before sealing existed is read transparently and re-sealed on the next publish.
A password set by a Joplin client over the sync API is kept only as a bcrypt
hash (never recoverable — the sync path never stores the plaintext at all), and
links protected that way (or before this feature existed) have nothing to
reveal until you set a new password from the web UI.

With SMTP configured, the panel can also **email the link** to a
comma-separated list of addresses (up to 10 per send, validated, per-user
rate limited, audited), optionally including the password — with a warning
that doing so makes the link no more secure than the email carrying it.

**Anonymous editing (optional).** Ticking **allow anyone with the link to
edit** puts a zero-JavaScript ✏️ Edit form on the public page: visitors can
change the note's *body* (never its title) through a plain textarea, still
behind the link's password if one is set — a password is recommended, though
not required. Edits are applied as the owner and sync to their Joplin clients
like any other change; they are rate limited per address and per link,
size-capped, conflict-checked, and audited, and an anonymous editor can only
change prose — they cannot introduce a new image/attachment reference (which
would otherwise pull an unrelated resource of yours). Only the note's owner
can turn anonymous editing on (a folder-share recipient who is allowed to
publish cannot). The server also keeps a one-slot
**pre-anonymous snapshot** — consecutive anonymous edits preserve the last
version *you* wrote — restorable from the note's panel with **Restore
pre-anonymous version**. Encrypted notes can never be opened for anonymous
editing.

The public page renders the note's Markdown (sanitized, no scripts, a
deliberately tighter Content-Security-Policy than the authenticated UI) —
including LaTeX math and syntax-highlighted code, exactly as on the
authenticated note view (see [Math and syntax
highlighting](#math-and-syntax-highlighting)) — and serves its
image/attachment resources from `/shares/{id}/resource/{id}`. A
password-protected link shows a password form first; a correct password sets
a short-lived, signed unlock cookie scoped to that one share (so a
password change immediately invalidates old unlock cookies). An expired link
shows "Link expired" instead of the note.

**Publishing and E2EE don't mix.** Publishing an E2EE-encrypted note is
allowed (the server doesn't refuse it), but the public page can never show
its content — since Noplin never has your keys, it re-checks the note's
encryption state on **every** request and shows "This published note is
end-to-end encrypted and cannot be displayed here" for as long as the note
stays encrypted. There's no stale rendered snapshot anywhere: a note that
later gets encrypted (or decrypted) simply reflects that on the very next
view of the public link.

### Pausing (suspending) a share

Any share you own can be **paused** without deleting it, and later
**resumed** — a self-service, owner-only control. While paused, a share is
denied at read time exactly as if it did not exist, but all of its settings
and recipients survive for when you resume it:

- A paused **person-to-person** note share disappears from the recipient's
  **Shared with me** sidebar and can no longer be opened by them.
- A paused **publish link** 404s for public visitors just like an unpublished
  one — the password, expiry, and anonymous-edit opt-in are all retained.

Enforcement is entirely server-side at read time, so it applies uniformly to
the public page, the unlock/resource routes, and the recipient's note view.
In the **Shared with others** table each row has **Pause** / **Resume** and
**Delete** buttons; publish links are paused server-side too, but the
**Published notes** table's primary action is **Unpublish** (re-publishing a
note clears any pause).

## Browser E2EE

Joplin's end-to-end encryption has always synced through Noplin as
passthrough ciphertext — the server stores and forwards encrypted items
without ever holding a key. Round 2 adds **browser-side decryption and
re-encryption**, so the web UI itself can view and edit E2EE-encrypted notes,
without changing that guarantee: the server remains permanently **key-blind**.

### How it works

- `GET /notes/{id}/raw` returns the note's raw ciphertext (the
  `encryption_cipher_text` property) plus the account's `masterKeys[]` array
  from its `info.json` sync-metadata item — **exactly what a real Joplin
  client already downloads on sync**. Each master key blob is itself still
  encrypted under your E2EE master password; the server only ever relays
  bytes it cannot read.
- A small, independently-written JavaScript crypto engine
  (`internal/web/static/vendor/e2ee/noplin-e2ee.js` — a clean-room
  reimplementation of the relevant slice of Joplin's `EncryptionService`, not
  a copy of Joplin's code) runs entirely in your browser: it derives a key
  from your master password with **PBKDF2-SHA512** (220,000 iterations for
  master keys, 3 for note/resource content — matching Joplin's own
  per-encryption-method iteration counts), unwraps the master key, and
  decrypts the note body with **AES-256-GCM**.
- Editing and saving re-encrypts the same way client-side and posts the new
  ciphertext to `POST /notes/{id}/raw`, which rejects anything that isn't a
  recognizable encrypted envelope (a cheap prefix check — the server still
  never parses or understands the plaintext structure).
- It's verified against **real ciphertext produced by the official `joplin`
  CLI 3.6.2** (`testdata/e2ee/`), not just self-consistency, via
  `make test-e2ee` (requires `node`; no-ops without it).

### Requirements and trust model

- **Requires HTTPS (or `localhost`).** Browser-side E2EE uses the WebCrypto
  API (`crypto.subtle`), which browsers only expose in a [secure
  context](https://developer.mozilla.org/en-US/docs/Web/Security/Secure_Contexts).
  Over plain HTTP, the password field is disabled with an explanatory
  message, and every crypto call fails closed with an explicit error rather
  than silently doing nothing.
- **The server never sees your keys or plaintext**, before or after this
  feature: your master password never leaves the browser, and the only
  things that ever cross the wire are ciphertext and already-encrypted
  master-key blobs — identical to what a desktop/mobile client already
  exchanges with any Joplin-compatible server.
- **This is a convenience, not a new trust boundary.** If you don't trust the
  server operator not to serve a subtly modified `noplin-e2ee.js` to your
  browser, treat browser-side decryption the same way you'd treat any
  web-based crypto tool — the CSP still forbids inline scripts and external
  hosts, and the JS is embedded in the binary (no runtime CDN fetch), but the
  operator ultimately controls what code your browser runs.
- **Publishing an encrypted note stays refused**, as described above — E2EE
  and public publishing are mutually exclusive by design.

## Two-factor authentication (2FA)

TOTP (RFC 6238) two-factor authentication, self-enrolled per user, with
recovery codes and optional admin oversight. Gated by the live-toggleable
`twofa.enabled` setting.

> **Scope: 2FA protects the web UI, not the sync API.**
>
> `POST /api/sessions` — how Joplin desktop, mobile and CLI clients log in —
> accepts an email and password with no second factor, matching stock Joplin
> Server. The sync protocol has no mechanism for an interactive challenge, so
> requiring one would break every client.
>
> The practical consequence is worth being explicit about: **enabling 2FA does
> not make your password sufficient-but-not-enough for your data.** An attacker
> who learns your password can point a Joplin client at the server and read,
> modify and delete everything in your account, and can publish your notes to
> public links — all without ever touching the web UI. 2FA raises the bar for
> the browser session (and therefore for admin actions), nothing more.
>
> So: use a strong, unique password even with 2FA enabled, and treat a password
> compromise as a full account compromise. If a password does leak, an admin
> reset (`noplin user reset-password`, or **Admin → Users → Reset password**)
> now revokes every existing session, including live sync sessions.
>
> Codes are accepted once each — a code observed in transit cannot be replayed
> within its ±30-second validity window.

### Enrolling

1. From **Account**, click **Set up 2FA**. Noplin generates a secret and
   shows a QR code (scan it with any standard authenticator app — Google
   Authenticator, Aegis, Bitwarden, 1Password, etc.; standard 6-digit codes,
   30-second period, SHA-1, fully interoperable).
2. Enter the current 6-digit code to confirm. On success, Noplin shows **10
   recovery codes** (`xxxxx-xxxxx` format) exactly once — save them somewhere
   safe. 2FA is now required on every future login.
3. You can **disable** 2FA from the same page at any time (requires a valid
   session; no code re-entry).

### Logging in with 2FA

Password login for a 2FA-enrolled account doesn't issue a session
immediately — it redirects to a short-lived (5 minute) challenge page asking
for a TOTP code **or** a recovery code. A recovery code works exactly once;
using one automatically retires it (it's marked used, not deleted, so it can
never be replayed).

### Admin oversight

From **Admin → Users**, an admin can:

- **Require 2FA** for a user — the account is confined to the `/account` page
  (and logout) on every login until they finish enrolling, everywhere else
  redirects there.
- **Reset 2FA** for a locked-out user — clears their secret, enrollment
  state, recovery codes, *and* the "required" flag (so a reset user isn't
  immediately re-locked before they can re-enroll with help).

### Why the sync API stays 2FA-free

2FA is enforced **only** at the web UI's `/login` → `/login/2fa` flow.
`internal/api` (the Joplin sync protocol) has no 2FA logic at all — a Joplin
desktop/mobile/CLI client authenticates with just email+password, exactly as
before. This is deliberate: those clients speak the fixed Joplin Server sync
protocol, which has no second-factor step, and there's no way to add one
without breaking compatibility with real Joplin apps. 2FA protects the
*browser* login (where a phishable/reusable session cookie is the higher-value
target); sync sessions are still bcrypt-password-gated and short-lived
(`session_ttl_hours`).

### Secret storage

TOTP secrets are encrypted at rest with **AES-256-GCM**, keyed by the same
server key as the setup-wizard bootstrap file (`secret_key` config, or a
generated `<data_dir>/secret.key`) — see [Multi-database
support](#multi-database-support). Recovery codes are stored **bcrypt-hashed**,
never in plaintext, and shown to the user only once at enrollment time.

## Email / SMTP

Outbound email (**password-reset links**, **folder-share invitations**,
**single-note share notices**, **new-user invites** and **published-link
mails**) is disabled by default. Configure it live from **Settings > Email (SMTP)** in
the admin web UI — server, port, TLS mode, credentials and From address —
and verify it with **Send test email**, which delivers a diagnostic message
that includes the running server version. The password is write-only: it is
sealed with the server key before storage and is never displayed again or
returned by any endpoint.

The `[smtp]` config-file section below is a **one-time seed**: it is copied
into the database on the first boot where no SMTP setting has ever been
stored (fresh install, or first boot after upgrading to a version with this
page). After that the admin page is authoritative and config-file changes
are ignored:

```toml
[smtp]
enabled  = true
host     = "smtp.example.com"
port     = 587
username = "noplin@example.com"
password = "app-password-or-smtp-credential"
from     = "Noplin <noplin@example.com>"
tls_mode = "starttls"
```

- `tls_mode = "starttls"` (default): connects in cleartext then upgrades to
  TLS if the server advertises `STARTTLS` (typical for port 587).
- `tls_mode = "tls"`: full/implicit TLS from the first byte (typical for port
  465).
- `tls_mode = "none"`: cleartext throughout — only appropriate for a trusted
  local relay (e.g. `localhost:25`).

With `smtp.enabled = false` (or the live `feature.smtp` setting off), the
**Forgot password** page shows an "email isn't configured" notice instead of
silently failing — there is no way to trigger a reset without a working
mailer. When enabled, `/forgot` always responds identically regardless of
whether the email address matches a real account (no account-existence
oracle), the reset link is single-use and expires after **one hour**, and
completing a reset invalidates every other session (web and API) on the
account.

When SMTP is enabled, inviting a recipient to a shared folder (see [Sharing &
publishing](#sharing--publishing)) — whether from the web UI or over the sync
API from a Joplin client — also sends them a notification email with the
notebook title and a link to their `/notebooks` page. This is
**best-effort and asynchronous**: it never blocks or fails the invitation, so
a misconfigured or unreachable mailer only means the recipient doesn't get an
email — the in-app invitation still appears under "Shared with you".

Both messages use the configured [branding](#branding) app name in place of
"Noplin" in their subject and body.

## Admin dashboard

Admin-only pages under `/admin/*` (visible to any user with `is_admin`):

- **Users** (`/admin/users`) — create/enable/disable/reset-password, plus
  Round 2 additions: set a per-user storage quota, and reset/require 2FA (see
  [Two-factor authentication](#two-factor-authentication-2fa)).
  Creating a user defaults to **Require password change at first login**: the
  server generates a strong temporary password and emails it in a "You have
  been invited" message (with SMTP off it is shown to you exactly once
  instead). Until the user completes their first web sign-in and chooses
  their own password, the web UI confines them to the change-password page
  and the sync API refuses the temporary credential outright — so an emailed
  password can never become a long-lived one. Untick the box to set a
  permanent password yourself; **permanent passwords are never emailed** (the
  invite email then tells the user you'll provide it directly). The same
  checkbox is available on the per-user password reset. Users can also change
  their own password any time under **Account → Change password**.
- **Settings** (`/admin/settings`) — live toggles for the eight
  `[features]`/`[metrics]`/`[quota]` settings listed in the [Configuration
  reference](#configuration): publishing, folder sharing, web JEX import, web
  JEX export, delta-with-items, metrics, SMTP (reflects `smtp.enabled`,
  informational — SMTP still needs a configured host to actually send), TOTP
  2FA, and the default storage quota.
  Each row shows the **effective** value and its **source** ("db" if an admin
  override exists, else "default" from `config.toml`), with a one-click
  "reset to default" to remove the override. Changes take effect for all
  requests within a few seconds (no restart) — the settings service caches
  reads for up to 5 seconds and refreshes immediately after its own writes.
  The same page also has a **Branding** card (app name, logo, favicon) — see
  [Branding](#branding) — and a **Note display** card: the default maximum
  note text width in pixels (600–3840, default 1200) and whether users may
  override it for themselves under **Account → Note display** (when
  disallowed, the account-page control disappears and stored overrides are
  ignored). Notes, images and code lay out to that width; images always scale
  to fit, and long code lines scroll instead of stretching the page. The
  public share page always uses the server default.
- **Database** (`/admin/database`) — the same health data as `noplin db
  status` (driver, reachability, schema version, table row counts), plus a
  button to run pending migrations from the browser.
- **Backup** (`/admin/backup`, sqlite driver only) — shows the snapshot
  directory, the last backup's time and outcome, and the next scheduled run;
  a "Run backup now" button takes a snapshot on demand; and a schedule form
  edits the schedule at runtime: an enable/disable toggle, an interval from
  1 hour to 1 month (entered as 1–744 hours or 1–31 days), and an anchor
  time-of-day ("at HH:MM", server-local) that phases runs into low-use
  hours — see [Backups](#backups) for the exact semantics. The saved
  schedule is stored in the settings table and takes effect within seconds,
  no restart; the config file's `[backup] enabled`/`interval` values are only
  the defaults until the first save. Manual runs and schedule changes are
  recorded in the audit log (`backup.run`, `backup.schedule_change`). The
  page (and manual backup) stays available even when scheduled backups are
  disabled; only on PostgreSQL/MySQL is it absent.
- **Audit log** (`/admin/audit`) — a paginated, filterable
  (by actor / action) log of security-relevant events: logins
  (success/failure), logouts, 2FA enroll/disable/admin-reset/admin-require,
  share create/invite/accept/reject/unshare/re-seal, recipient
  access-change and recipient-publish toggles, single-note share invite/remove,
  publish/unpublish, anonymous edits and pre-anonymous restores of published
  notes, published-link emails, user create/disable/enable/password-reset,
  new-user invites sent, forced-password-change flags, self-service password
  changes, settings/quota changes, branding changes, SMTP config/test,
  first-run setup, migrations run, JEX imports/exports, manual backups,
  backup-schedule changes, and audit-log trims. Every row records
  actor, action, target, a short detail string, client IP, and timestamp.
  The page's **Trim log** action prunes old entries: rows older than a
  chosen number of days (minimum 7, server-enforced) are first archived to a
  `<UTC yyyymmdd-hhmm>.auditlog` file (JSON Lines, one entry per line, mode
  0600) in the backup directory (`backup.dir`), then deleted from the
  database — the archive is fsynced to disk before any row is removed, and
  the delete is bounded to the archived id range, so no entry is ever lost.
  The trim itself is audit-logged (`audit.trim`). Works on all database
  backends.

### Per-user quotas

Each user has an owner-charged running total (`total_size`, maintained
incrementally on every item write/delete — not recomputed on the fly) checked
against `max_total_size` (per-user, sortable from Admin → Users →
**Quota**) if set, else the global default (`quota.default_max_total_size`,
live-toggleable). Storage is charged to the **owner** of an item, not
whoever edits it — so a read-write collaborator editing a shared note draws
against the folder owner's quota, matching Joplin's own shared-item
accounting. Exceeding the quota on an upload that would *increase* an
account's total size fails the write with **HTTP 413** (both at the sync API
and the web editor); shrinking or no-op writes are never blocked by quota.
`0` means unlimited (the default for both the per-user and global settings).

## Branding

Admins can replace "Noplin" with their own product name, and upload a logo
and favicon, from **Admin → Settings**:

- **App name** (up to 64 characters) replaces "Noplin" in the UI, the public
  share page footer, and outbound email (password reset, share invitations).
- **Logo and favicon** accept PNG, JPEG, WebP, or SVG (SVG is sanitized on
  upload — see below); the favicon additionally accepts `.ico`. Size limits
  are 512 KiB for the logo and 128 KiB for the favicon. Uploads are stored in
  the database, not the filesystem, so they survive a redeploy and work the
  same way across all three database backends.
- **Sensible defaults ship built in** — a bundled logo and favicon render
  until an admin uploads a replacement, and "Reset to default" removes an
  override at any time.
- Assets are served at `/branding/logo`, `/branding/favicon`, and
  `/favicon.ico` with HTTP caching (`ETag`/304, cache-busted automatically on
  every change), so a normal page render never touches the stored blob.

**Uploaded SVGs are sanitized, not merely validated.** An admin-uploaded SVG
is re-serialized through a strict allowlist rather than trusted as-is: a
DOCTYPE is rejected outright, and `<script>`, `<foreignObject>`, `<style>`,
event-handler attributes, and any `href`/`xlink:href` reference are dropped —
the same class of protection as the note-body sanitizer, applied here to an
asset every single page load fetches. Every branding change (app name, logo,
favicon — including resets) is recorded in the [audit log](#admin-dashboard).

## Metrics

A Prometheus-format `/metrics` endpoint, served on a **separate listener**
(`metrics.listen`, default `127.0.0.1:9101`) — it is never exposed on the
main app port, so exposing metrics to a monitoring network doesn't also
expose the sync/web API. Disabled by default (`metrics.enabled = false`,
live-toggleable as `feature.metrics`).

```toml
[metrics]
enabled = true
listen  = "127.0.0.1:9101"
token   = "a-long-random-bearer-token"   # optional
```

Exposed metrics include: `noplin_http_requests_total` /
`noplin_http_request_duration_seconds` (by handler, route class, method,
status), `noplin_sync_item_uploads_total` / `_downloads_total`,
`noplin_reconciler_passes_total` / `_pass_duration_seconds` (the share
reconciler), `noplin_backup_last_run_timestamp_seconds` /
`_last_status`, `noplin_db_up` (by driver), and `noplin_active_sessions`.

If `metrics.token` is set, scrapes must present
`Authorization: Bearer <token>` (constant-time compared) or get a 401. Example
Prometheus scrape config:

```yaml
scrape_configs:
  - job_name: noplin
    static_configs:
      - targets: ["127.0.0.1:9101"]
    bearer_token: "a-long-random-bearer-token"   # omit if metrics.token is empty
```

Because the metrics listener defaults to loopback, a remote Prometheus
instance needs either an SSH tunnel, a firewalled internal network path, or
`metrics.listen` changed to a non-loopback address (in which case set
`metrics.token` — the endpoint has no other access control).

## Sync performance

### Delta-with-items

When a Joplin client syncs, it first pulls a **delta** (the list of changed
items) and then downloads each changed item's content one request at a time.
Noplin can collapse that second step: with **delta-with-items** enabled, every
entry in a delta page carries the changed item's parsed content inline
(`jopItem`), so an up-to-date client applies the page directly and issues
**zero** per-item content downloads. A client that doesn't understand the
capability is unaffected — the feature only inlines content when the client
opts in, and a plain delta is served otherwise. End-to-end-encrypted items
ride through inline exactly like any other content and are decrypted on the
client as usual; the server never reads them.

This is **on by default**. Because inlining content makes delta pages larger,
each page is held to a byte budget (`delta_max_response_bytes`, default 4
MiB): a page that would exceed it is truncated and the client simply paginates,
so cursor/resume semantics are unchanged (a single oversized item still ships,
since the client would have had to download it anyway).

An admin can turn the whole optimization off live from **Admin → Settings**
(the `feature.delta_with_items` kill switch) without a restart; the config
default is `features.delta_with_items` and the env override is
`NOPLIN_FEATURES_DELTA_WITH_ITEMS` (see [Configuration](#configuration)). It is
verified against the official `joplin` CLI 3.6.2 in the integration suite: a
fresh sync makes no per-item content GETs with it on, falls back cleanly with
it off, and E2EE items sync and decrypt either way.

## Web JEX import/export

Any logged-in user can import a `.jex` archive into their **own** account
from **Import** in the web UI (`GET`/`POST /import`), gated by the
live-toggleable `feature.web_jex_import` setting and capped at
`jex.max_import_bytes` (default 100 MiB). The web form and CLI share
`internal/jex.ImportWithMode` (folders → resources → notes → tags → note-tags
ordering, per-type result summary, audit log on success or failure).

### Import modes

| Mode | Behavior |
| --- | --- |
| **additive** (default) | Remap every archive id to a new id. Safe to re-run; never overwrites existing notes. |
| **overwrite** | Wipe all of *your* owned items and shares first, then import **preserving** archive ids. Requires typing your account email (web and CLI `--confirm`). |
| **merge-newest** | Preserve ids. On a collision with an item you own, keep the side with the larger Joplin `updated_time` prop; ties prefer the archive. Whole items only (no field-level merge). |
| **backup-wins** | Preserve ids; on collision always take the archive. |
| **local-wins** | Preserve ids; on collision keep the server copy and skip the archive item. |

Items that are only *shared into* your account are never overwritten, even if
an archive id collides. `share_id` / `is_shared` are always cleared on import
(live shares are not restored from JEX).

### Wipe all my notes

The same Import page (and `noplin user wipe-data --email … --confirm …`) can
delete every notebook, note, tag, resource and share **you own**, and leave
any folder-share memberships you hold as a recipient. Your login, password,
2FA, and sessions stay. Typed confirmation must match your email
(case-insensitive). Shares are torn down before items so no orphan share rows
remain.

### Notebook delete and note move

On a notebook you own, **Delete this notebook…** removes the folder and its
full subtree of notes and nested notebooks (typed confirm: notebook title or
`DELETE`). On a note page, **Move to** relocates the note into another notebook
you own (share stamps follow the destination folder).

### Web export

Any logged-in user can also **export** their notes to a `.jex` archive from
**Export** in the web UI (`GET /export`), gated by the live-toggleable
`feature.web_jex_export` setting. The page first shows pre-flight item counts,
then you choose a **scope**:

- **My notes** — everything you own.
- **Shared with me** — the items other users have shared into your account.
- **A single notebook** — that notebook and everything under it (its whole
  subtree of sub-notebooks and notes, plus the resources those notes link to
  and the tags applied to them).

Two export paths are offered:

- **Server export** (`POST /export.jex`) streams the archive straight from the
  server. Because the server is key-blind, any **E2EE-encrypted** item is
  **skipped** and reported as a warning count — the server can't decrypt it,
  so it can't put readable content in the archive.
- **Browser decrypted export** (E2EE accounts) fetches the items and your
  (still-encrypted) master keys, decrypts everything **in your browser** with
  your E2EE master password, and assembles a real Joplin `.jex` archive
  entirely client-side before downloading it — the server never sees a key or
  any plaintext. Items that fail to decrypt become per-item warnings rather
  than failing the whole export. This requires JavaScript and a [secure
  context](#browser-e2ee).

  > **Note:** the browser export builds the **entire archive in memory** before
  > downloading it, so a very large account can be constrained by available
  > browser RAM. For a whole-account operator export that streams to disk, use
  > the CLI `noplin export` instead.

Only one export per user runs at a time (a second concurrent request is
bounced), and every export is recorded in the [audit log](#admin-dashboard).
Unlike the web UI, the CLI `noplin export` can target *any* account and always
streams the whole account to a file or stdout.

## Backups

> Running the Docker install? Its compose file mounts the snapshot directory
> to `./backups` on the host — see the backup & restore runbook in
> [DOCKER.md](DOCKER.md).

**SQLite only.** Noplin's built-in backups are single-file SQLite snapshots
taken with `VACUUM INTO` (safe to run while the server is live). Because all
data — **users, notes, notebooks, tags, resources/attachment blobs, sessions,
shares, and settings — lives in the one `noplin.sqlite` database**, a single
snapshot is a complete backup of the entire server. There are no separate
blob files to back up.

If you've switched `[db] driver` to `postgres` or `mysql`, this mechanism
does not apply — `VACUUM INTO` is SQLite-specific SQL and will fail against
those backends. The `/admin/backup` page is not available there. Set
`backup.enabled = false` and use your database server's
own backup tooling instead (`pg_dump`/`pg_basebackup`/continuous archiving
for PostgreSQL; `mysqldump`/`mariabackup`/binlog-based tooling for
MySQL/MariaDB) — see [Multi-database support](#multi-database-support).
(The [audit-log trim](#admin-dashboard) still works on every backend; its
`.auditlog` archives go to `backup.dir` regardless of driver.)

### Automatic snapshots

Configured under `[backup]` (see [Configuration](#configuration)). With the
defaults, the running server writes one snapshot per 24h to
`<data_dir>/backups`, keeps the newest 14, and gzips them. Snapshots are named
`noplin-<UTC-timestamp>.sqlite` (or `.sqlite.gz`).

The schedule is editable at runtime from `/admin/backup` (admin-only):
enable/disable, an interval from 1 hour to 1 month (1–744 hours or 1–31
days), and an anchor time-of-day (server-local) that phases runs into
low-use hours. Runs sit on a deterministic grid — a fixed reference date at
the anchor time plus whole multiples of the interval — so a 6-hour interval
anchored at 03:00 always fires at 03:00/09:00/15:00/21:00, the schedule
survives restarts unchanged, and a run missed while the server was down is
skipped, not made up. A saved schedule is stored in the settings table and
from then on overrides the config file's `[backup] enabled`/`interval`
values, which serve only as defaults until that first save (the same
precedence as SMTP settings); changes take effect within seconds, no
restart. The page shows the last backup's time and outcome and the next
scheduled run; both persist across restarts.

Every user can see (but not change) the backup state: the account page shows
a read-only **Server backups** card with the last and next backup times —
no paths or error details — hidden entirely when backups are unavailable.

### Manual snapshot

```sh
noplin backup --config /etc/noplin/config.toml
```

Admins can also trigger one from the web UI's backup page (available whenever
the driver is sqlite, even with scheduled backups disabled).

### Audit-log archives

The admin audit page's **Trim log** action (see [Admin
dashboard](#admin-dashboard)) writes its `<UTC yyyymmdd-hhmm>.auditlog`
archives to the same `backup.dir`. Snapshot retention only ever prunes
`noplin-*.sqlite[.gz]` files, so archives accumulate until you remove them
yourself.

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
make test-pg       # store conformance suite against a throwaway postgres:16 container
make test-mysql    # store conformance suite against a throwaway mariadb:11 container
make test-e2ee     # browser E2EE crypto conformance against real Joplin ciphertext
make test-rsa      # browser RSA/PPK share-key crypto vs node-rsa + @joplin/lib oracles
make test-jopitem  # delta-with-items jopItem builder vs the real @joplin/lib unserialize
make test-export-js # browser decrypted-JEX-export stack: packs a JEX, extracts it with system tar, imports it into the real joplin CLI
```

`make integration` installs the official `joplin` CLI (3.6.2) under
`integration/` via npm, builds the server binary once, and drives the CLI as a
real sync client against a **throwaway** Noplin instance in a temp directory. It
requires `node`/`npm`. The harness only touches `t.TempDir()` and the
`integration/` directory — it never reads or writes an existing Joplin profile
or install on your machine. `make test-pg`/`make test-mysql` require `docker`
and no-op without it; the browser-crypto/format conformance targets
(`make test-e2ee`, `test-rsa`, `test-jopitem`, `test-export-js`) require
`node` and no-op without it (`test-rsa` and `test-jopitem` also use the
`@joplin/lib`/`node-rsa` packages installed by `make integration`, and
`test-export-js` additionally uses a system `tar` and the real `joplin` CLI
when present). Note that the jopItem builder and browser E2EE/RSA/export
crypto also run as ordinary `go test` cases, so `make test` already exercises
them when `node` is available.

## Security notes

- **Passwords** are hashed with **bcrypt** (cost 12); plaintext is never stored.
  Admin → Settings configures min length and optional complexity (uppercase,
  lowercase, digit, special). Rules apply when a password is **set or changed**;
  existing passwords are grandfathered. Admins can require a password change at
  next web sign-in for one user or all users (sync API sessions are revoked and
  blocked until the web change completes — Joplin clients have no equivalent
  prompt).
- **Sessions** are opaque tokens with a configurable TTL (`session_ttl_hours`,
  default 12h) for both API and web, swept hourly. Users can list and close
  their own web and sync sessions on **Account**. Disabling a user revokes all
  of their sessions.
- **2FA** (TOTP + recovery codes) is available for the web UI login — see
  [Two-factor authentication](#two-factor-authentication-2fa). The Joplin sync API
  remains password-only by protocol (no change in v1.0.3).
- **Rate limiting:** login endpoints (`POST /api/sessions` and `POST /login`)
  are per-client-IP rate limited (fixed window, `security.login_max_attempts`
  per `security.login_window`, both configurable — default 20 attempts per
  15 minutes), with a process-wide bcrypt concurrency cap
  (`security.login_bcrypt_concurrency`, default 4). Unauthenticated public
  share GETs use a separate budget (default 5× login max; see
  `public_share_rate_multiplier` / `NOPLIN_SECURITY_PUBLIC_SHARE_*`). Limit
  hits are written to the audit log (`security.rate_limit`); admins can enable
  immediate or daily email alerts per attack class under Settings (SMTP
  required).
- **Trusted-proxy client IP resolution.** `X-Real-IP`/`X-Forwarded-For` are
  only honored — for rate limiting, the audit log, and any other client-IP use
  — when the request's direct peer is trusted, via one of two modes:
  - `security.trusted_proxies = ["10.0.0.0/8", ...]` — a CIDR allowlist; a
    peer outside it is rejected and its RemoteAddr is used verbatim, ignoring
    any proxy headers it sends (so a client can't just claim to be
    `X-Real-IP: 1.2.3.4` to dodge rate limiting).
  - `security.trusted_proxy_count = N` — trust proxy headers unconditionally
    and read the client as the entry `N` hops from the right of
    `X-Forwarded-For` (use this when you can't enumerate proxy IPs as CIDRs,
    e.g. behind a cloud load balancer with a rotating IP pool).
  - With neither set (the default), proxy headers are **never** honored and
    the direct TCP peer is always used — safe by default, but wrong for every
    reverse-proxy deployment, so set one of these when you put Noplin behind
    nginx (see [deploy/nginx-noplin.conf](deploy/nginx-noplin.conf)).
- **CSRF & headers:** the web UI enforces CSRF tokens and same-origin
  Origin/Referer checks on state-changing requests, and sends
  `Content-Security-Policy`, `X-Content-Type-Options: nosniff`, and
  `X-Frame-Options: DENY`. Session cookies are HttpOnly and (with
  `secure_cookies`) Secure. The public `/shares/{id}` publish page uses an
  even tighter, script-free CSP of its own.
- **Request limits:** three independent, configurable body-size caps —
  `max_request_size` (the `/api` sync protocol, default 250 MiB),
  `security.max_web_request_size` (the web UI's other routes, default 4 MiB),
  and `jex.max_import_bytes` (the web `/import` upload specifically, default
  100 MiB).
- **systemd hardening:** the provided unit runs as an unprivileged user with
  `NoNewPrivileges`, `ProtectSystem=strict`, dropped capabilities, a syscall
  allowlist, and W^X memory. See [deploy/noplin.service](deploy/noplin.service).
- **LaTeX rendering never writes attacker-controlled text to server logs.**
  The MathML library Noplin uses for [math rendering](#math-and-syntax-highlighting)
  prints recovered parse panics and the offending TeX to `os.Stdout` (a log-
  injection risk on deployments that capture stdout into the log stream); `noplin
  serve` parks `os.Stdout` on `/dev/null` before handling any request to close
  that off, independent of the MathML output sanitization itself.
- **Always run behind TLS.** Bind Noplin to loopback and terminate TLS in a
  reverse proxy (see [deploy/nginx-noplin.conf](deploy/nginx-noplin.conf)); keep
  `secure_cookies = true`. **HSTS is not set by Noplin itself** — it terminates
  plain HTTP behind the proxy, so add `Strict-Transport-Security` at the TLS
  edge once you're confident TLS is permanently in place (a commented-out
  example is in `deploy/nginx-noplin.conf`; start with a short `max-age`
  while testing, then raise it, and only add `includeSubDomains`/`preload` if
  *every* subdomain is HTTPS).

## Future directions

The larger items previously listed here have now shipped. Notebook sharing and
note publishing, the additional storage backends (PostgreSQL, MySQL/MariaDB),
and browser-side E2EE shipped earlier; a later round added the
[delta-with-items](#sync-performance) sync optimization, browser-side E2EE key
sealing for [encrypted notebook shares](#sharing--publishing),
[share-invitation email](#email--smtp), and [web JEX
export](#web-jex-importexport) (server-streamed and browser-decrypted). This
round added [server-rendered LaTeX math and syntax
highlighting](#math-and-syntax-highlighting), a first-party live-preview
[editor](#editor) (replacing EasyMDE), and admin-configurable
[branding](#branding) (app name, logo, favicon). See the respective sections
above.

What remains are deliberate, honestly-scoped limitations rather than
half-built seams:

- **The web UI can use E2EE keys but cannot generate them.** There is no
  browser flow to create a Joplin public/private keypair (ppk). A user who has
  never turned on encryption in a Joplin desktop/mobile/CLI client has no key
  to seal a shared notebook to (or to unseal one with), so they must run a
  Joplin client once to create their keys first. Sealing and unsealing, once
  keys exist, are fully implemented in the browser.
- **Browser decrypted export builds the whole archive in memory.** The
  client-side E2EE export (see [Web JEX
  import/export](#web-jex-importexport)) assembles the entire `.jex` in browser
  RAM before downloading, so a very large encrypted account can hit browser
  memory limits. The CLI `noplin export` streams to disk and has no such
  ceiling (but, being server-side, exports only what the server can read —
  i.e. it can't decrypt E2EE items).

## License

MIT — see [LICENSE](LICENSE).
