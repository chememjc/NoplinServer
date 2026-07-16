# Noplin Server — Architecture

This document describes how Noplin Server is built: its request flow, the
Joplin sync protocol as Noplin reimplements it, the data model, a per-file
tour of every source file, the testing strategy, and the seams left open for
future work. It complements the README (install/config/usage); anything about
running the server lives there, not here.

Noplin is a clean-room, single-binary reimplementation of the Joplin sync
server. It speaks the Joplin sync HTTP protocol well enough that the official
desktop/mobile/CLI clients sync against it unmodified, adds a server-rendered
web UI that is itself a first-class sync client, and ships operational
niceties (scheduled SQLite backups, JEX import/export, a CLI). It is written
in Go with a pure-Go SQLite driver (`modernc.org/sqlite`), so `CGO_ENABLED=0`
static builds work everywhere.

The protocol was reconstructed by reading the Joplin client library and
writing down its observable behavior; no Joplin code is vendored or copied.
The definitive record of that reverse engineering is
[`testdata/FORMAT.md`](testdata/FORMAT.md), which this document points at
rather than restating.

---

## 1. System overview

### 1.1 Request flow

```
                                    ┌────────────────────────────────────────┐
                                    │            noplin (one process)         │
  Joplin desktop / mobile / CLI     │                                         │
  ─────────────────────────────►    │   http.ServeMux (cmd/noplin/serve.go)   │
        HTTPS  /api/...             │        │                                │
                                    │        ├── /api/  → internal/api        │
  Browser (web UI)                  │        │            (Joplin sync API)   │
  ─────────────────────────────►    │        │                                │
   nginx (TLS, X-Real-IP)  HTTP     │        └── /      → internal/web        │
                                    │                     (server-rendered UI)│
                                    │                                         │
                                    │   both call ─► internal/service ◄─ JEX  │
                                    │                     │                   │
                                    │               internal/store (interface)│
                                    │                     │                   │
                                    │               internal/store/sqlite     │
                                    │                     │                   │
                                    │            internal/db  (two pools)     │
                                    │                     │                   │
                                    └─────────────────────┼───────────────────┘
                                                          ▼
                                                  noplin.sqlite (WAL)
```

Noplin terminates plain HTTP and is designed to sit behind a reverse proxy
(nginx) that handles TLS and sets `X-Real-IP`/`X-Forwarded-For` (the login
rate limiters read those headers, see §4). A single `http.ServeMux` in
`serve.go` splits traffic:

- **`/api/...`** is the Joplin sync protocol, served by `internal/api`. Sync
  clients authenticate with an `X-API-AUTH` session header.
- **everything else** is the web UI, served by `internal/web` (when
  `web.enabled`), using a cookie session and CSRF protection.

Both front ends are thin: they parse HTTP, then call the **`internal/service`**
domain layer, which is the *only* place items are mutated. The service layer
talks to persistence through the **`internal/store`** interface, implemented
today by **`internal/store/sqlite`** over the two-pool **`internal/db`**
handle. JEX import/export (`internal/jex`) and the CLI (`cmd/noplin`) reuse
the same service layer, so data written by any path is immediately visible to
all the others.

### 1.2 Design principles

- **Verbatim content storage with an extracted index.** Every uploaded object
  is stored byte-for-byte in `items.content`. Noplin never rewrites a client's
  bytes. For objects that are serialized Joplin items (`<32hex>.md`), it *also*
  parses the metadata tail and copies a handful of fields into indexed
  `jop_*` columns (`jop_id`, `jop_parent_id`, `jop_share_id`, `jop_type`,
  `jop_encryption_applied`, `jop_updated_time`). Those columns exist purely so
  the server can route, list, and delta items without re-parsing blobs; the
  content is the source of truth. Raw blobs (`.resource/<id>`, `info.json`)
  leave the `jop_*` columns zero-valued.

- **A single write path that records change rows.** All item mutations funnel
  through `service.Items.Save`/`Delete`. Each mutation writes the item row and
  a matching row in the `changes` table **in the same transaction**. That
  invariant is what makes edits from the sync API, the web UI, or a JEX import
  all propagate to sync clients identically: the change log is the sync feed,
  and nothing can change an item without appending to it.

- **Single-writer SQLite with a separate reader pool.** `internal/db` opens
  two `*sql.DB` pools against the same file: a **writer** pool capped at one
  connection and opened with `_txlock=immediate`, and a **reader** pool of up
  to eight connections. WAL mode lets readers run concurrently with the
  writer. Because there is exactly one writer connection, every write
  transaction is serialized process-wide and `BEGIN IMMEDIATE` takes SQLite's
  write lock up front — this is the concurrency backbone the lock and delta
  logic rely on for atomicity without extra application-level locking.

- **Clean-room protocol spec.** The wire format and item serialization were
  derived by observation and documented prose-first in `testdata/FORMAT.md`,
  then reimplemented and pinned with independently generated fixtures. No
  Joplin source is reproduced. Protocol constants that clients string-match on
  (error codes, `type_` values, lock types) are treated as a frozen ABI.

---

## 2. The Joplin sync protocol, as Noplin implements it

Everything in this section lives under `internal/api` (HTTP surface) and
`internal/service` (behavior). The endpoint map:

| Method | Path | Handler | Auth | Purpose |
|---|---|---|---|---|
| GET | `/api/ping` | `handlePing` | none | Liveness; returns `{status, message}` |
| POST | `/api/sessions` | `handleSessionCreate` | none (rate-limited) | Login → `{id, user_id}`; `id` is the `X-API-AUTH` token |
| GET | `/api/items/<addr>` | `itemStat` | session | Item metadata (`itemJSON`) |
| DELETE | `/api/items/<addr>` | `itemDelete` | session | Delete item (missing = no-op) |
| GET | `/api/items/<addr>/content` | `itemGetContent` | session | Raw stored bytes (`application/octet-stream`) |
| PUT | `/api/items/<addr>/content` | `itemPutContent` | session | Upload/replace content |
| GET | `/api/items/root:/:/delta` | `itemDelta` | session | Change feed page |
| GET | `/api/items/<addr>/children` | `itemChildren` | session | Prefix listing (offset paginated) |
| PUT | `/api/batch_items` | `handleBatchPut` | session | Bulk upload (≤1 MB summed) |
| DELETE | `/api/batch_items` | `handleBatchDelete` | session | Bulk delete (≤100 names) |
| POST | `/api/locks` | `handleLockAcquire` | session | Acquire/refresh a sync lock |
| GET | `/api/locks` | `handleLockList` | session | List active locks |
| DELETE | `/api/locks/{name}` | `handleLockRelease` | session | Release lock `<type>_<clientType>_<clientId>` |
| GET | `/api/shares` | `handleSharesList` | session | Always empty (sharing unimplemented) |
| GET | `/api/share_users` | `handleShareUsersList` | session | Always empty |
| POST | `/api/events` | `handleEvents` | session | Only `syncStart` accepted (no-op) |
| POST | `/api/debug` | `handleDebug` | session | Dev builds only (`env="dev"`); `clearKeyValues` drops locks |

### 2.1 Sessions and `X-API-AUTH`

`POST /api/sessions` takes `{email, password}` (JSON, or form-encoded as a
fallback) and returns `{"id": <sessionID>, "user_id": <userID>}`. The client
sends that `id` back as the `X-API-AUTH` header on every subsequent request.
`Server.authed` resolves the header to an enabled user via
`service.Auth.SessionUser`; a missing/expired session or disabled account
yields **403 Forbidden**, never 401 — Joplin clients treat 403 as "session
expired, re-login automatically" and 401 as a hard credential failure, so the
403 choice is deliberate (see the comment in `api/api.go`). Sessions are
API-kind (`SessionKind = 1`) and expire `session_ttl_hours` after creation.

### 2.2 Item addressing forms

`parseItemPath` (`api/items.go`) accepts two addressing conventions the Joplin
client uses interchangeably, plus an operation suffix:

| Input after `/api/items/` | Parsed name | Notes |
|---|---|---|
| `<name>` | `<name>` | "id form" |
| `<name>/content` | `<name>`, op `content` | |
| `root:/<name>:` | `<name>` | "path form" |
| `root:/<name>:/content` | `<name>`, op `content` | |
| `root` or `root:/:` | `""` (the sync root) | |
| `root:/:/delta` | `""`, op `delta` | delta feed |
| `<prefix>/children` or `<prefix>/*` | prefix, op `children` | listing |

Suffix detection (`/content`, `/delta`, `/children`) is stripped first, then
the `root:/…:` wrapper is unwrapped by `rootFormRe`. The empty name is the
sync root: it has no metadata (`itemStat` 404s), cannot be written
(`itemPutContent` 400s) and cannot be deleted (`itemDelete` 405s).

### 2.3 Serialized item format

A serialized Joplin item is UTF-8 text of up to three blocks joined by blank
lines: an optional **title** line, an optional **body** (notes only, only when
non-empty), and a mandatory **props tail** of `key: value` lines whose last
line is always `type_: <n>`. Prop lines never contain blank lines, so the tail
is whatever follows the *last* blank line in the content. Timestamps are
ISO-8601 UTC millis; certain prop values are escaped (`\n`/`\r` doubling).

The full behavioral spec — block assembly, the backward-scan unserialize
algorithm, per-`type_` field order, the timestamp/geolocation/boolean encoding
quirks, the 4-step escape cascade, the E2EE-reduced `serializeForSync` shape,
and the exact validation regexes — is in **`testdata/FORMAT.md`**. Noplin's
parser (`internal/serial`) implements the subset it needs; it does **not**
re-serialize from scratch except in the web UI and JEX paths, where it
preserves unknown props verbatim to round-trip byte-exactly.

`type_` values Noplin recognizes (from `model.go`): Note 1, Folder 2, Setting
3, Resource 4, Tag 5, NoteTag 6, MasterKey 9, Revision 13. Only 1/2/4/5/6
carry a serialized `.md` item Noplin indexes.

### 2.4 Delta protocol

Clients pull changes by polling `GET /api/items/root:/:/delta?cursor=&limit=`.
`service.Delta.Changes` implements it:

- **Cursor = the id of the last raw change row.** The cursor is opaque to the
  client. Internally, `changes.counter` (autoincrement) gives total ordering
  and `changes.id` is the value handed out. To resume, Noplin looks up the
  change row by id to recover its `counter`, then selects rows with a strictly
  greater counter (`ChangesAfter`). The cursor advances to the id of the last
  **raw** row fetched on the page, *before* compression — so a compressed-away
  row is never re-served and the client never stalls.
- **`resyncRequired`.** If the cursor id is unknown (row pruned by retention,
  or bogus) or belongs to another user, `Delta.Changes` returns
  `ErrResyncRequired`, which the API renders as **400 + `code:"resyncRequired"`**.
  Clients respond by discarding their cursor and doing a full sync. An empty
  cursor means "from the beginning" (counter 0).
- **Per-page compression.** Within a single page, `compressChanges` collapses
  the multiple change rows an item accumulated into one entry, keeping the
  latest row's identity (id/name) with a merged type, in that row's position:

  | Prev type | Next type | Merged |
  |---|---|---|
  | create | update | **create** |
  | create | delete | **delete** |
  | update | update | **update** |
  | update | delete | **delete** |
  | delete | create | **create** |
  | (any other pair) | | next |

  For a non-delete surviving entry, the handler re-reads the item's current
  metadata by name and stamps the real `updated_time`/`jop_updated_time`; if
  the item is already gone (a later page carries its delete), the stale entry
  is skipped. `has_more` is `len(raw) >= limit` on the **raw** rows, so
  pagination is driven by unfiltered fetch size, not the compressed count.
- **`jopItem` is deliberately omitted** from `DeltaItem`. Including a
  serialized item body in the delta would signal "delta-with-items" capability
  to the client and make it skip content downloads; Noplin doesn't implement
  that optimization, so the field is never emitted (see the comment in
  `delta.go`).

### 2.5 Locks

The sync-lock protocol (`internal/service/locks.go`, `internal/api/locks.go`)
provides short-TTL advisory locks so multiple clients coordinate sync
sessions.

- **Types:** `LockSync = 1` (shared — many clients may hold one) and
  `LockExclusive = 2` (used for sync-target migrations / `info.json` updates —
  excludes everything else). Client types: Desktop 1, Mobile 2, CLI 3.
- **TTL:** locks older than `lock_ttl_seconds` (default 180) are expired.
  `Acquire` first deletes expired rows, then evaluates conflicts against the
  still-active set; `List` filters by the same cutoff.
- **Conflict codes:** an incoming lock that collides returns **409** with a
  frozen `code`:

  | Situation | Error | HTTP + code |
  |---|---|---|
  | Any foreign exclusive lock active | `ErrHasExclusiveLock` | 409 `hasExclusiveLock` |
  | Requesting exclusive while a foreign sync lock is active | `ErrHasSyncLock` | 409 `hasSyncLock` |
  | Bad type/client/id parameters | `ErrInvalidLock` | 422 |

  A client's own locks never conflict with itself (matched by
  `clientType`+`clientId`); re-acquiring just refreshes `updated_time` while
  keeping the original lock id.
- **Atomicity.** `Acquire` runs entirely inside one `WriteTx`: delete-expired,
  read-active, conflict-check, upsert, re-read. Because the writer pool is a
  single connection with `BEGIN IMMEDIATE`, this whole read-modify-write is
  serialized against every other writer — no lost updates, no TOCTOU between
  the conflict check and the upsert.
- **Release** parses the lock name `"<type>_<clientType>_<clientId>"` and
  deletes that row; a missing lock releases successfully (idempotent).
- **Modern clients disable locks upstream.** Joplin clients since ~3.6.x have
  the lock mechanism hard-disabled (`LockHandler.acquireLock` returns null), so
  a foreign exclusive lock does **not** block a modern client's sync. Noplin
  still implements the wire protocol correctly for older clients; the
  integration test `TestLockAPIWithModernClient` pins both facts.

### 2.6 E2EE passthrough

Noplin has no key material and never decrypts. When a client encrypts an item,
the serialized `.md` it uploads has `encryption_applied: 1` and the ciphertext
in `encryption_cipher_text`, with the routing props (`id`, `parent_id`,
`share_id`, `updated_time`, `type_`, …) still in plaintext (the reduced
`serializeForSync` shape, `FORMAT.md` §6). Noplin stores the bytes verbatim,
extracts `jop_encryption_applied` into its index, and serves them back
unchanged. `TestE2EEPassthrough` asserts the server stores opaque ciphertext,
flags every note encrypted, and never leaks the plaintext marker. The web UI
refuses to render or edit an encrypted note (§4).

### 2.7 info.json

`info.json` is the sync-target descriptor the client reads/writes at the sync
root to record protocol version and E2EE state. To Noplin it is just another
item: a non-`.md` name, stored verbatim with zero `jop_*` columns. Noplin
neither special-cases nor validates it; treating it as opaque content is what
lets the client own the sync-target format.

### 2.8 Error envelope and frozen codes

API errors render as `{"error": <message>, "code"?: <code>}` with an HTTP
status (`api/errors.go`, `errorBody`). The `code` strings are matched
*literally* by Joplin clients and **must not change**:

| Constant | String | Where |
|---|---|---|
| `CodeResyncRequired` | `resyncRequired` | 400, bad/old delta cursor |
| `CodeHasExclusiveLock` | `hasExclusiveLock` | 409, lock conflict |
| `CodeHasSyncLock` | `hasSyncLock` | 409, lock conflict |
| `CodeIsReadOnly` | `isReadOnly` | defined for share/read-only rejection (not yet emitted) |

`mapServiceErr` translates the service layer's sentinel errors into these wire
errors, keeping the HTTP-status/`code` policy in one place. Unknown/internal
errors become an opaque **500** with a generic message and a server-side log
line, so implementation detail never leaks to clients.

---

## 3. Data model

Schema lives in `internal/db/migrations/0001_init.sql`; Go structs in
`internal/model/model.go`. All `*_time` columns are **unix milliseconds**.

### 3.1 `users`
`id` (32-hex), `email` (unique, `COLLATE NOCASE`), `password_hash` (bcrypt
cost 12), `full_name`, `is_admin`, `enabled`, `max_item_size` (per-user upload
cap in bytes, 0 = unlimited), `created_time`, `updated_time`. Disabled users
fail login identically to unknown emails. `email` collation is case-insensitive
so `A@x` and `a@x` are the same account.

### 3.2 `sessions`
`id`, `user_id` (FK, `ON DELETE CASCADE`), `kind` (1 = API, 2 = web),
`csrf_token` (web only), `created_time`, `updated_time`. Expiry is
`created_time + TTL` (a fixed lifetime from login, not sliding — nothing
updates `updated_time` after creation). Indexed on `user_id` and
`created_time` (the retention job prunes by `created_time`).

### 3.3 `items`
`id` (32-hex), `user_id` (FK, cascade), `name`, `content` (BLOB, the verbatim
upload), `content_size`, the six `jop_*` index columns, `created_time`,
`updated_time`. `UNIQUE (user_id, name)` makes a `(user, name)` pair the
addressable identity; `id` is an internal surrogate. Indexes on
`(user_id, jop_id)` and `(user_id, jop_type)` back `ItemByJopID` (web UI note
lookup) and `ItemMetasByJopType` (notebook/note listing). The `jop_*` columns
default zero/empty for raw blobs, letting the same table hold both serialized
items and binary resource data.

### 3.4 `changes`
`counter` (INTEGER PRIMARY KEY AUTOINCREMENT — total order), `id` (unique
opaque cursor value), `user_id`, `item_id`, `item_name`, `type` (1 create,
2 update, 3 delete), `created_time`. Indexed on `(user_id, counter)` for delta
paging and `item_id` for the retention supersession check.

- **`counter` ordering.** Delta paging is `WHERE counter > ? ORDER BY counter
  LIMIT ?`. Autoincrement guarantees strictly increasing, gap-tolerant order
  even across concurrent writers (there's only one writer connection, so
  assignment is serialized).
- **Delete rows outlive their item.** When an item is deleted, its `items` row
  is removed but a `type=3` change row remains, referencing the now-gone
  `item_id`/`item_name`. That row is how other clients learn to delete their
  local copy on the next delta pull. Retention never prunes create/delete rows
  (see below), so a full resync always reconstructs the correct end state.

### 3.5 `locks`
Composite PK `(user_id, lock_type, client_type, client_id)` plus `id` and
`updated_time`. The PK is what makes `UpsertLock` a natural
insert-or-refresh: re-acquiring the same logical lock updates `updated_time`
and keeps the original `id`. No FK to users (locks are ephemeral and
TTL-swept).

### 3.6 `schema_migrations`
`version` (PK), `applied_time`. Managed by `db.Migrate`: embedded
`migrations/*.sql` files named `<version>_<desc>.sql` are sorted by version and
each unapplied one runs in its own transaction, recording its version on
success. Idempotent and forward-only.

### 3.7 Retention / compression semantics
`service.Retention.RunOnce` (scheduled hourly from `serve.go`) prunes in one
write transaction:

- **Superseded change rows** older than `change_ttl_days` (default 180):
  `PruneSupersededChanges` deletes only `type=update` rows that have a newer
  change (any type) for the same `item_id`. Create and delete rows are always
  kept, so history compaction never breaks a full resync — it only drops
  intermediate update rows that a later change already subsumes.
- **Expired sessions** older than `session_ttl_hours`.

Because a pruned cursor is exactly the `resyncRequired` trigger (§2.4),
retention and the delta cursor contract are two halves of one design:
Noplin can bound change-log growth precisely because clients can always
recover a lost cursor by resyncing.

---

## 4. Per-file reference

### `cmd/noplin` — the binary and CLI

- **`main.go`** — Entry point and subcommand dispatch (`serve`, `migrate`,
  `user`, `backup`, `export`, `import`, `version`). Holds the `usage` text and
  the build-stamped `version` var (`-ldflags "-X main.version=…"`). Unknown
  command or missing args exit 2; a returned error exits 1.
- **`serve.go`** — Wires the whole server. Loads config, opens the DB, runs
  migrations, builds the sqlite store, installs a SIGINT/SIGTERM cancel
  context, optionally starts the backup scheduler and always starts the hourly
  retention loop, then mounts `/api/` (`api.New`) and, if enabled, `/`
  (`web.New`) on a root mux and serves with a 15 s read-header timeout and a
  15 s graceful-shutdown budget. **Gotcha:** `backupNow` is a single closure
  used *both* as the scheduler's job and the web UI's "backup now" button; it's
  `nil` when backups are disabled, which is exactly how the web layer decides
  to hide the backup page. `ReadHeaderTimeout` is set but no full read/write
  timeout, because sync uploads can legitimately be large and slow.
- **`user.go`** — `noplin user add|list|enable|disable|reset-password`.
  `bcryptCost = 12` (kept identical to the web UI's cost so hashes are
  interchangeable). Passwords come from `--password` or `$NOPLIN_PASSWORD`.
  `openStore` here also runs migrations, so the CLI works against a fresh DB.
- **`backup.go`** — `noplin backup` runs one snapshot + prune and prints the
  path; same logic as the scheduled job, exposed for cron. `--dir` and
  `--no-gzip` override config.
- **`jex.go`** — `noplin export`/`import` for JEX archives, streaming to/from a
  file or `-` (stdout/stdin). Import remaps every id (safe to repeat) and
  prints a per-type summary plus skipped entries to stderr.

### `internal/config` — configuration

- **`config.go`** — TOML config with `NOPLIN_*` env overrides (nested sections
  as `NOPLIN_BACKUP_DIR` etc.). `Default()` is a working dev config;
  `Load(path)` layers file → env → derived defaults (e.g. `backup.dir` defaults
  to `<data_dir>/backups`) → `Validate()`. Validation enforces a non-empty
  listen addr, an absolute `http(s)` `base_url` (its host is the web CSRF
  origin check), `env ∈ {prod,dev}` (dev enables `/api/debug`), a known log
  level, positive TTLs/limits, and a parseable positive backup interval.
  Typed accessors (`SessionTTL`, `LockTTL`, `ChangeTTL`, `DBPath`,
  `BackupInterval`) convert scalar config into durations/paths. **Gotcha:**
  `MaxItemSize` (per-user, enforced in the service) and `MaxRequestSize`
  (whole-request cap, enforced by middleware) are different limits.

### `internal/model` — shared types

- **`model.go`** — Domain structs (`User`, `Session`, `Item`, `Change`,
  `Lock`) and the protocol enums (`ChangeType`, `LockType`, `ClientType`,
  `Jop*` type ids, `SessionKind`). **Invariant:** the numeric enum values are
  wire/serialization constants and must not change. `NewID()` returns a random
  32-char lowercase hex id (16 crypto-random bytes; panics if `crypto/rand`
  fails, which is unrecoverable). `IsJoplinItemName` matches `^[0-9a-zA-Z]{32}\.md$`
  — the gate that decides whether an upload's props tail gets parsed.

### `internal/db` — SQLite pools and migrations

- **`db.go`** — Opens the **two pools**: `Writer` (`SetMaxOpenConns(1)`,
  `_txlock=immediate`) and `Reader` (`SetMaxOpenConns(8)`). Shared pragmas:
  `busy_timeout=5000`, `journal_mode=WAL`, `foreign_keys=1`,
  `synchronous=NORMAL`. Creates the data dir at 0700. **Gotcha:** all writes
  must go through `Writer` and all reads through `Reader`; mixing them defeats
  the single-writer invariant that the lock/delta atomicity depends on.
- **`migrate.go`** — Embeds `migrations/*.sql`, parses `<version>_<name>.sql`,
  sorts, rejects duplicate versions, and applies each unapplied migration in
  its own transaction with a `schema_migrations` bookkeeping row. The
  `schema_migrations` table itself and the applied-set query run directly on
  `Writer` (outside a migration tx).
- **`migrations/0001_init.sql`** — The full initial schema (§3).

### `internal/store` — persistence interface

- **`store.go`** — Defines `Q` (the query set, usable on the read pool or
  inside a write tx) and `Store` (`Read() Q`, `WriteTx(fn)`, `Close`). Lookup
  methods return `(nil, nil)` on no-match. `ErrDuplicate` is the
  backend-neutral unique-violation sentinel. **This is the seam** a second
  backend implements (see §6).

### `internal/store/sqlite` — SQLite implementation

- **`sqlite.go`** — `Store` holding the `*db.DB` and a cached read-`queries`.
  `WriteTx` calls `Writer.BeginTx` (which is `BEGIN IMMEDIATE` thanks to the
  pool DSN), runs `fn` against a tx-bound `queries`, and commits or rolls back.
  `queries` works against any `dbtx` (either `*sql.DB` or `*sql.Tx`), so the
  same query code serves reads and writes. `mapErr` string-matches
  `"UNIQUE constraint failed"` → `store.ErrDuplicate`.
- **`items.go`** — Item CRUD. **Gotcha:** `itemMetaCols` selects `X'' AS
  content` (a zero-length blob) so "meta" queries scan into the same
  `model.Item` struct without loading potentially large blobs; only
  `ItemByName`/`ItemByJopID` load real content. `ItemMetasByPrefix` uses
  `LIKE ? ESCAPE '\'` with `escapeLike` neutralizing `%`/`_`/`\` so a literal
  wildcard in a name can't widen the match.
- **`changes.go`** — Change insert/lookup/paging and
  `PruneSupersededChanges` (the correlated-subquery delete described in §3.7).
- **`locks.go`** — `Locks` (active-since filter), `UpsertLock` (the
  `ON CONFLICT … DO UPDATE SET updated_time` insert-or-refresh keyed on the
  composite PK, preserving `id`), `DeleteLock`, `DeleteLocksBefore`.
- **`users.go`, `sessions.go`** — Straightforward CRUD with `sql.ErrNoRows` →
  `(nil, nil)`.

### `internal/serial` — Joplin item (de)serialization

- **`serial.go`** — The **lenient parser** used on the sync upload path.
  `ParseProps` normalizes CRLF→LF, trims trailing newlines, isolates the tail
  after the last `\n\n`, and splits `key: value` lines (rejecting missing
  colons, empty keys, or keys containing whitespace; requiring the last key to
  be `type_`). `ExtractFields` pulls the indexed fields, validating `id`
  (32-hex, lowercased) and `type_` (positive int) and parsing `updated_time`.
  Also holds `ParseTime`/`FormatTime` (ISO-8601 UTC millis; empty ⇄ 0) and the
  `Escape`/`Unescape` pair. **Gotcha:** this parser deliberately preserves
  unknown keys and interprets only what the server indexes — the content is
  stored verbatim regardless.
- **`doc.go`** — The **round-tripping parser** (`Doc`) used by the web editor
  and JEX. `ParseDoc` splits title/body/props preserving raw (escaped) prop
  values and file order; `Bytes()` reassembles byte-exactly (title escaped,
  body raw, props `key: value` joined with `\n`, blocks joined with `\n\n`, no
  trailing newline). `GetProp`/`SetProp` un/escape around the raw store, and
  **`SetProp` inserts new keys immediately before the trailing `type_` line**
  (so an edited doc stays structurally valid). **Gotcha / inconsistency:**
  `ParseDoc` trims whitespace around keys and treats any whitespace-only line
  as the block boundary, whereas `ParseProps` rejects keys with spaces and
  splits strictly on `\n\n` — the two parsers have slightly different notions
  of a valid tail (see §7).

### `internal/service` — domain logic (the single write path)

- **`errors.go`** — Sentinel errors (`ErrMalformed`, `ErrTooLarge`,
  `ErrResyncRequired`, `ErrHasExclusiveLock`, `ErrHasSyncLock`,
  `ErrInvalidLock`, `ErrBadCredentials`) that the API maps to HTTP
  status/codes. Also the package doc.
- **`items.go`** — **The single write path.** `Save` validates the name
  (non-empty, ≤512 bytes, no NUL, no leading `/`, no `..`), enforces
  `user.MaxItemSize`, and for `<32hex>.md` names extracts the `jop_*` fields
  via `serial.ExtractFields` (a parse failure is `ErrMalformed`). Then, in one
  `WriteTx`: look up the existing item by `(user, name)`; if absent, insert
  with a fresh id and `create` change; if present, update in place (keeping the
  original id/created_time) and record an `update` change. `Delete` similarly
  removes the item and records a `delete` change, but is a **no-op for a
  missing item** (per protocol — deleting nothing succeeds). **Gotcha:** for
  `.md` items the serialized `share_id` wins over the `?share_id=` query
  param; the query param only sets `JopShareID` for non-`.md` blobs. Both
  mutation and its change row commit atomically or not at all — this is the
  invariant the whole sync feed rests on.
- **`delta.go`** — `Delta.Changes` and the page shaping described in §2.4,
  including `compressChanges`/`mergeChangeType` and the deliberate omission of
  `jopItem`. `defaultLimit` from config, `maxLimit` hard-capped at 1000.
- **`locks.go`** — `Locks.Acquire`/`Release`/`List` and validation, per §2.5.
  All of `Acquire` runs in a single `WriteTx` for atomic conflict-check +
  upsert.
- **`auth.go`** — `Login` (bcrypt verify → create session; web sessions also
  get a CSRF token), `SessionUser` (resolve id → enabled user, checking kind
  and `created_time + TTL`), `Logout`. Unknown email and disabled account fail
  identically to a wrong password. **Gotcha:** the anti-timing branch runs
  `bcrypt.CompareHashAndPassword` against a placeholder string to equalize
  timing — but the placeholder isn't a valid bcrypt hash, so it errors out
  *before* doing the expensive hash, meaning the timing-equalization is largely
  ineffective (see §7).
- **`retention.go`** — `RunOnce` (prune superseded changes + expired sessions
  in one tx, then log counts) and `Schedule` (ticker loop, default 1h, errors
  logged not fatal).

### `internal/api` — the Joplin sync HTTP surface

- **`api.go`** — `Server` struct, route table (`routes`), `handlePing`, the
  `authed` wrapper (403-not-401), and `itemJSON`/`toItemJSON`. `compatVersion
  = "3.4.3"` is the server version advertised in the version handshake.
  `/api/debug` is only registered in `env="dev"`.
- **`middleware.go`** — Wraps every request with a panic recover (logs stack,
  returns opaque 500), a debug access log, the **X-API-MIN-VERSION gate**, and
  a `MaxBytesReader` capping the body at `MaxRequestSize`. **Gotcha (412
  version gate):** if the client asserts `X-API-MIN-VERSION` and it parses to a
  version greater than `compatVersion`, the request is rejected **412
  Precondition Failed** with an "upgrade Joplin Server" message; an absent or
  unparseable header skips the check (backward compatible).
- **`version.go`** — `parseSemver`/`semverLess` (major.minor.patch, extra
  labels after `-` ignored).
- **`errors.go`** — `Error` type, constructors (`errBadRequest`,
  `errForbidden`, `errNotFound`, `errTooLarge`, `errUnprocessable`,
  `errConflict`, `errResyncRequired`), the frozen `Code*` constants, and
  `writeError` (renders `Error` as `errorBody`, coerces unknown errors to
  500). **Gotcha:** `errForbidden` = **403** is used for auth failures because
  Joplin auto-re-logins on 403.
- **`sessions.go`** — `POST /api/sessions`, JSON or form body, rate-limited,
  bad creds → 403.
- **`items.go`** — `parseItemPath` (§2.2) and every item handler: stat, get/put
  content, delete, delta, children (base64 offset cursor, `maxPage = 100`).
  `readUploadBody` accepts raw `application/octet-stream` or a `multipart/
  form-data` `file` field (tooling parity). `mapServiceErr` centralizes
  service-error → wire-error translation. Content GET sets
  `Content-Disposition: attachment` + `X-Content-Type-Options: nosniff`.
- **`batch.go`** — `PUT`/`DELETE /api/batch_items`. Put caps the summed body at
  1 MB and returns a per-name `{item|error}` map; delete caps at 100 names and
  reports per-name results (missing → 404 entry). **Gotcha:** `batchEntryError`
  carries `httpCode` because clients classify per-item 409/413 rejections from
  that field.
- **`locks.go`** — Lock acquire/list/release handlers. **Gotcha:** lock JSON
  uses **camelCase** (`clientType`, `clientId`, `updatedTime`) unlike item JSON
  which is snake_case — the wire shapes differ by object type and both are
  fixed.
- **`events.go`** — `POST /api/events` (only `syncStart`, else 404) and the
  dev-only `POST /api/debug` (`clearKeyValues` drops the user's locks via a
  far-future cutoff).
- **`shares.go`** — `GET /api/shares` and `/api/share_users` return empty
  collections. Sharing is unimplemented, but clients probe these on every
  login, so returning the official server's empty shape keeps sync clean.
- **`limiter.go`** — Per-IP fixed-window login limiter (`clientIP` prefers
  `X-Real-IP`, then first `X-Forwarded-For`, then `RemoteAddr`). **Gotcha:**
  `newLoginLimiter(max, _)` ignores its second (duration) arg and hardcodes a
  15-minute window; `api.New` passes `SessionTTL()` which is discarded.

### `internal/web` — the server-rendered web UI (a first-class sync client)

Every note/notebook mutation goes through `service.Items`, so browser edits
record change rows and sync to Joplin apps like any other client.

- **`web.go`** — `Handler`, route table, embedded templates/static assets
  (`go:embed`), template parsing (each page composed with `layout.html`; a
  `dict` func supports the recursive folder-tree template), rendering
  (buffered so a template error doesn't emit a half-page), markdown rendering
  (goldmark GFM, **unsafe HTML renderer deliberately off** — raw HTML is
  escaped), CSRF/same-origin machinery, flash cookies, and per-response
  security headers (`Content-Security-Policy` self-only + `data:` images +
  inline styles for EasyMDE; `X-Content-Type-Options`, `X-Frame-Options:
  DENY`). `authed` requires a valid **web-kind** session and enforces CSRF on
  non-GET; `adminOnly` adds an `IsAdmin` check. **Gotcha:** CSRF is
  origin/referer host match (against `base_url`'s host) **plus** a
  constant-time token compare; the login POST has no session yet so only the
  origin check applies.
- **`auth.go`** — Login form/submit (sets an `HttpOnly`, `SameSite=Lax`,
  optionally `Secure` session cookie) and logout (clears it). Login verifies
  same-origin and the rate limiter before checking credentials.
- **`notes.go`** — Notebook tree (`loadFolders`→`buildTree`), note listing
  (`notesInFolder`), and the view/edit/save/create/delete handlers plus
  notebook create. Titles are recovered by parsing each item's content with
  `serial.ParseDoc`. Saving an edit mutates the parsed `Doc` (title/body,
  bumping `updated_time`) and re-saves via `items.Save(jopID+".md", …)` — so the
  round-trip preserves unknown props. **Gotcha:** encrypted notes (`jop_
  encryption_applied`) are shown as a notice and cannot be viewed/edited in the
  browser (no keys server-side). `normalizeBody` strips CRLF so stored bodies
  are LF-only, matching the serializer.
- **`docs.go`** — `buildNoteDoc`/`buildFolderDoc` construct fresh items whose
  prop tail replicates the **exact key order** of
  `testdata/serialized/note_full.md` / `folder.md` (title/body are separate
  blocks). **Gotcha:** this fixed prop order is a Joplin-schema historical
  artifact (`FORMAT.md` §3), so these builders must be kept in lockstep with
  the fixtures; items get `source="noplin"` / `source_application=
  "com.curtisanalytical.noplin"` for visible provenance.
- **`admin.go`** — User admin (list/create/toggle-enabled/reset-password;
  can't disable yourself; `bcryptCost = 12` matching the CLI) and the backup
  admin page (visible only when `backupNow != nil`), whose "run now" invokes
  the injected backup closure and flashes the resulting path or error.
- **`limiter.go`** — A copy of the API's per-IP login limiter, duplicated
  (not imported) to keep the web package self-contained.
- **`templates/`** — `layout.html` (shell: nav, flash, `{{template "body"}}`,
  EasyMDE + `site.css` + deferred `app.js`), plus `login`, `notebooks`,
  `note`, `note_edit`, `admin_users`, `admin_backup`, `error`. Escaping is
  Go's `html/template` autoescaping; rendered note bodies are the only
  pre-sanitized `template.HTML`.
- **`static/`** — `site.css`, `app.js` (progressive enhancement: confirm
  dialogs and upgrading the body textarea to EasyMDE; the UI works with JS
  off), and the vendored EasyMDE 2.20.0 (CSS/JS/LICENSE/VERSION) so there's no
  runtime CDN dependency (CSP forbids external hosts).

### `internal/backup` — SQLite snapshots

- **`backup.go`** — `Run` takes a consistent snapshot via **`VACUUM INTO ?`**,
  optionally gzips it (fsync + remove raw), and prunes to `Retain` newest.
  **Gotcha (VACUUM INTO vs C backup API):** `modernc.org/sqlite` is pure Go
  with no online-backup C API, so `VACUUM INTO` is used instead — it produces a
  clean, defragmented copy and is safe to run concurrently with WAL readers and
  writers. It must run **outside a transaction** (hence on the raw `*sql.DB`,
  never a tx) and its path is a bound parameter (the driver supports binding
  for `VACUUM INTO`, so no manual quoting). `uniqueBase` checks *both*
  `.sqlite` and `.sqlite.gz` so a fast schedule reusing a timestamp can't
  collide. Snapshot names sort chronologically by the fixed-width
  `noplin-YYYYMMDD-HHMMSS` layout, which is what makes `Prune`'s lexical sort
  correct. **Operational note:** `serve.go` runs the snapshot on the *writer*
  pool (`d.Writer`), which is single-connection, so a snapshot occupies the one
  writer connection for its duration.
- **`scheduler.go`** — `Runner` (mutex-guarded last-run `Status` for the web
  UI) and `Schedule` (ticker; **first run after one full interval**, not at
  boot, so startup pays no snapshot cost; errors logged, loop continues).

### `internal/jex` — JEX import/export

- **`export.go`** — Streams a user's items as an uncompressed tar: each
  serialized item as `<jop_id>.md` (verbatim bytes) and each resource's blob as
  `resources/<jop_id>[.<file_extension>]`. A missing/unparseable resource blob
  is a warning, not a failure. `extRe` restricts the file-extension suffix to
  alphanumerics (defense in depth). Tar headers leave `Format` unset so
  `archive/tar` picks the narrowest USTAR-compatible encoding.
- **`import.go`** — Two-pass import. Pass 1 streams the tar once, buffering
  small `.md` entries in memory and spooling resource blobs to a temp dir (so a
  huge archive never sits fully in RAM). **Remapping rules:** every archive id
  is reassigned a fresh `NewID()` (importing the same archive twice always
  yields new, distinct items — collision-safe/idempotent-as-additive);
  `parent_id`/`note_id`/`tag_id`/`conflict_original_id` and in-body
  `:/`​`<id>` resource references are rewritten to the new ids; an unresolved
  `parent_id` is reparented to root (empty), while a note_tag with a dangling
  `note_id`/`tag_id` is **skipped** (recorded in `Stats.Skipped`);
  `share_id`/`is_shared` are cleared (a share can't survive an id remap);
  E2EE-flagged items are imported verbatim (still encrypted — no keys).
  Import order is folders → resources (+blobs) → notes → tags → note_tags;
  unsupported `type_`s are noted and skipped. **Gotcha:** each item is written
  through `items.Save` (atomic per item); the `store.Store` param is accepted
  for a possible future single-transaction import but not yet used that way.

---

## 5. Testing architecture

Five layers, from pure unit tests up to a real-client end-to-end harness.

**Unit tests (`go test ./...`).**
- `internal/config/config_test.go` — defaults valid, file+env layering,
  validation rejects bad values.
- `internal/db/db_test.go` — open + migrate is idempotent.
- `internal/store/sqlite/sqlite_test.go` — CRUD for users/sessions/items,
  change ordering + prune, lock upsert/expiry, and `WriteTx` rollback (the
  atomicity guarantee the service layer relies on).
- `internal/service/retention_test.go` — `RunOnce` prunes the right rows;
  `Schedule` stops on context cancel.
- `internal/backup/backup_test.go` — snapshot is openable, gzip variant,
  prune keeps newest and ignores unrelated files, snapshots while another
  connection holds the DB open, rapid-gzip succession, and same-second unique
  naming (exercising `uniqueBase`).

**Fixture-driven serialization tests (`internal/serial`).** The reverse-
engineered format is pinned by eight hand-built fixtures in
`testdata/serialized/*.md` with an `EXPECTED.json` oracle (byte length,
trailing-newline flag, `type_`, title/body, `updated_time`, raw props).
`fixtures_test.go` asserts `ParseProps`/`ExtractFields` match the oracle;
`doc_test.go` asserts every fixture **round-trips byte-exactly** through
`ParseDoc → Bytes` and that edits preserve unknown props and insert new props
before `type_`. This is what proves Noplin's output is byte-compatible with
real Joplin without shipping any Joplin code.

**Protocol conformance suite (`internal/api/api_test.go`).** Spins up the
handler in-process and drives the wire protocol: ping is public, auth is
required (403), bad login, the 412 version precondition, item round-trip in
**both** addressing forms, 404/no-op stat/delete, malformed-item rejection,
the full delta lifecycle, the lock protocol (codes and conflicts), batch
items, children listing, and events/debug.

**Fuzzing.** `FuzzParseProps` (`internal/serial/serial_test.go`) asserts the
parser never panics on arbitrary bytes and never returns success with empty
props — the parser runs on every untrusted upload, so crash-freedom matters.

**Integration harness with the real Joplin CLI (`integration/`, build tag
`integration`, `make integration`).** `harness.go` builds the real `noplin`
binary once per run, starts `noplin serve` on a free port with a temp
data dir, waits for `/api/ping`, and drives the **official `joplin` npm CLI
3.6.2** (installed under `integration/node_modules`) as a sync client against
it. Everything stays inside `t.TempDir()` and `integration/`. What each test
proves:
- `sync_test.go / TestFirstSync` — end-to-end: create user, configure a
  profile, make a notebook+note, sync, then a second fresh profile for the same
  user sees the notebook. (Its header comment is a historical note from when
  only `/api/ping` existed; it now exercises the full path.)
- `hardening_test.go` — two-client convergence, delete propagation, resource
  blob byte-identity (verified by querying the server DB directly), forced
  `resyncRequired` recovery (wiping `changes` mid-sync), the lock API vs a
  modern lock-disabled client, and E2EE passthrough (server stores ciphertext,
  never leaks plaintext).
- `webflow_test.go` — the web UI is "just another client": an edit and a
  new note created through the browser (cookie + CSRF) reach a real Joplin CLI
  via normal sync; and a full JEX round-trip (noplin export → noplin import
  into a second account → official CLI imports the same archive).

### Testing layers at a glance

| Layer | Location | Proves |
|---|---|---|
| Unit | `internal/*/*_test.go` | Each component in isolation (store atomicity, config, backup, retention) |
| Serialization fixtures | `internal/serial` + `testdata/` | Byte-exact Joplin format compatibility |
| Protocol conformance | `internal/api/api_test.go` | Wire behavior, status codes, frozen error codes |
| Fuzz | `serial.FuzzParseProps` | Untrusted-input crash-freedom |
| Integration | `integration/` (real joplin CLI) | Real clients sync; web UI and JEX interop |

---

## 6. Extension points

The codebase leaves deliberate seams for the roadmap items.

**Adding a database backend (MySQL/MariaDB, Postgres).** Implement the
`store.Store` and `store.Q` interfaces in `internal/store/store.go` — nothing
above the store layer knows about SQLite. Concretely: create a new package
`internal/store/<backend>` with a `Store` type providing `Read() Q`,
`WriteTx(ctx, fn)`, `Close()`, and a `Q` implementation of all the
user/session/item/change/lock methods, returning `(nil, nil)` on no-match and
mapping unique-violations to `store.ErrDuplicate`. Preserve the two behavioral
contracts the SQLite backend upholds: `WriteTx` must serialize writers and keep
item+change writes atomic, and `changes.counter` must be a strictly increasing
total order. Then swap the constructor in `cmd/noplin/serve.go` (and
`openStore` in `cmd/noplin/user.go`) based on config. The schema in
`migrations/` is the reference DDL to port.

**Implementing sharing.** The schema and API already carry the headroom:
`items.jop_share_id` (indexed intent) and the `share_id`/`is_shared` props are
extracted and stored, and `GET /api/shares` / `/api/share_users` exist as
empty-list stubs (`api/shares.go`) that clients already probe on every login.
The `CodeIsReadOnly` (`isReadOnly`) error constant is defined and ready for
read-only share rejections. Building sharing means giving those endpoints real
collections, honoring `share_id` in item routing/visibility, and emitting
`isReadOnly` where appropriate — without changing the frozen error strings.

**Browser-side E2EE.** The web UI currently refuses encrypted notes because
the server has no keys (`notes.go` short-circuits on `jop_encryption_applied`).
A future direction is client-side (in-browser) decryption/encryption so the web
UI can view/edit E2EE notes without the server ever seeing plaintext — the
storage side already passes ciphertext through untouched, so this is purely a
browser-crypto addition layered on the existing passthrough.

**`jopItem` delta optimization.** `DeltaItem` intentionally omits the
serialized item body today (`delta.go`). Implementing the delta-with-items
capability — inlining item content in the delta response so clients skip a
per-item content GET — is a bounded optimization: populate `jopItem` and
advertise the capability, at the cost of larger delta pages. The comment in
`delta.go` marks exactly where and why it's currently withheld.

---

## 7. Notes and inconsistencies observed

These are observations from reading the code, recorded for future attention
(not defects addressed here):

1. **Login timing mitigation is largely ineffective.** `service/auth.go`
   compares against a placeholder `"$2a$12$????…"` to equalize timing on
   unknown/disabled accounts, but that string isn't a valid bcrypt hash, so
   `bcrypt.CompareHashAndPassword` errors out before doing the expensive hash —
   the intended constant-time behavior isn't achieved.
2. **Two serial parsers with divergent leniency.** `serial.ParseProps`
   (upload path) rejects keys containing whitespace and splits strictly on the
   last `\n\n`; `serial.ParseDoc` (web/JEX path) trims keys and treats any
   whitespace-only line as the boundary. The same content could parse
   differently through the two paths at the margins.
3. **`mergeChangeType` delete→create branch is effectively unreachable for
   real data.** `service/items.go` gives a re-created item a *new* `item_id`
   (the old item was deleted, so `existing == nil`), and compression keys on
   `item_id`, so a `delete` then `create` for the same `item_id` doesn't arise
   from the normal write path; the branch is defensive only.
4. **Dead limiter parameter.** `api.newLoginLimiter(max, _ time.Duration)`
   ignores its duration argument (hardcodes 15 min); `api.New` passes
   `SessionTTL()` which is silently discarded.
5. **Session `updated_time` is never updated.** Expiry is fixed from
   `created_time`; there is no `UpdateSession`, so the `updated_time` column is
   effectively write-once and sessions don't slide.
6. **Backups occupy the single writer connection.** `serve.go` runs
   `VACUUM INTO` on `d.Writer` (max 1 conn); for the snapshot's duration no
   other write transaction can proceed. Running it on the reader pool would
   avoid blocking writers, at the cost of the current single-writer simplicity.
7. **Folder cycles are dropped from the tree.** `web.buildTree` attaches each
   node to its parent if present; a parent/child cycle would leave both nodes
   off the root list and thus invisible in the sidebar (a corrupt-data edge
   case, not reachable via normal use).
```
