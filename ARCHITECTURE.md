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
in Go with pure-Go database drivers (`modernc.org/sqlite`,
`github.com/jackc/pgx/v5`, `github.com/go-sql-driver/mysql`), so
`CGO_ENABLED=0` static builds work everywhere regardless of which of the
three supported database backends (§8) is in use.

This document's sections 1-7 describe the Round 1 core (protocol, data
model, request flow) and remain accurate; §8-§13 cover everything Round 2
added on top of it — multi-database support, folder sharing and note
publishing, browser-side E2EE, TOTP 2FA, and the admin platform (settings,
setup wizard, quotas, metrics, audit log). **Round 3** builds on those same
seams rather than adding new subsystems: the delta-with-items sync
optimization (§2.4), browser-side E2EE key sealing for encrypted folder shares
(§11.5), scoped and browser-decrypted web JEX export (§11.6), and
share-invitation email (§12.6) — the extension points §6 previously listed as
open. **Round 4** adds three more: server-side LaTeX math and syntax
highlighting rendering (§15), a first-party CodeMirror live-preview editor
replacing EasyMDE (§16), and admin-configurable branding — app name, logo,
favicon (§17) — plus the persistent notebooks sidebar and collapsed sharing
panels folded into §4's `internal/web` tour. §14 is a running list of
observed inconsistencies across all four rounds.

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
   nginx (TLS, trusted-proxy IP)    │        └── /      → internal/web        │
                                    │                     (server-rendered UI)│
                                    │                                         │
                                    │   both call ─► internal/service ◄─ JEX  │
                                    │           (access, shares, twofa, ...)  │
                                    │                     │                   │
                                    │               internal/store (interface)│
                                    │                     │                   │
                                    │               internal/store/sqldb      │
                                    │               (+ store/dialect, §8)     │
                                    │                     │                   │
                                    │            internal/db  (dialect-aware) │
                                    │                     │                   │
                                    └─────────────────────┼───────────────────┘
                                                          ▼
                                        sqlite (WAL) | postgres | mysql

     Metrics: a SEPARATE listener (metrics.listen, §13.4) — never the app port.
```

Noplin terminates plain HTTP and is designed to sit behind a reverse proxy
(nginx) that handles TLS and, when configured as a trusted proxy (§13.6),
forwards the real client IP. A single `http.ServeMux` in `serve.go` splits
traffic:

- **`/api/...`** is the Joplin sync protocol, served by `internal/api`. Sync
  clients authenticate with an `X-API-AUTH` session header. No 2FA at this
  layer, ever — see §12.4.
- **everything else** is the web UI, served by `internal/web` (when
  `web.enabled`), using a cookie session, CSRF protection, and (optionally)
  a 2FA login gate (§12.3). The one exception is the public `/shares/{id}`
  publish page (§10.2), which serves unauthenticated.

Both front ends are thin: they parse HTTP, then call the **`internal/service`**
domain layer, which is the *only* place items are mutated. The service layer
talks to persistence through the **`internal/store`** interface, implemented
today by the dialect-agnostic **`internal/store/sqldb`** (backed by
**`internal/store/dialect`**, §8) over the dialect-aware **`internal/db`**
handle, which opens SQLite, PostgreSQL, or MySQL/MariaDB depending on
`[db] driver`. JEX import/export (`internal/jex`) and the CLI (`cmd/noplin`)
reuse the same service layer, so data written by any path is immediately
visible to all the others.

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
| POST | `/api/shares` | `handleShareCreate` | session | Create a folder share (`folder_id` + optional `master_key_id`) or publish a note (`note_id` + optional `password`/`expires_time`) |
| GET | `/api/shares` | `handleSharesList` | session | The caller's own owned shares |
| GET | `/api/shares/{id}` | `handleShareGet` | **none** | Published-note metadata only; folder shares and suspended (paused) links 404 regardless of ownership |
| DELETE | `/api/shares/{id}` | `handleShareDelete` | session | Unshare / unpublish (owner only) |
| POST | `/api/shares/{id}/users` | `handleShareUserAdd` | session | Invite a recipient by email (folder shares only) |
| GET | `/api/shares/{id}/users` | `handleShareRecipientsList` | session | List a share's recipients (owner only) |
| GET | `/api/share_users` | `handleShareUsersList` | session | The caller's own **incoming** invitations |
| PATCH | `/api/share_users/{id}` | `handleShareUserRespond` | session | Accept (`status:1`) or reject (`status:2`) an invitation |
| DELETE | `/api/share_users/{id}` | `handleShareUserDelete` | session | Leave (invitee) or remove a recipient (owner) |
| GET | `/api/users/{email}/public_key` | `handleUserPublicKey` | session | A user's E2EE **ppk** (`{id, keySize, publicKey}` from their `info.json`), for sealing a folder-share key to them client-side. `id` is the ppk's own id, not the account id (§11.5) |
| POST | `/api/events` | `handleEvents` | session | Only `syncStart` accepted (no-op) |
| POST | `/api/debug` | `handleDebug` | session | Dev builds only (`env="dev"`); `clearKeyValues` drops locks |

Round 2 fully implements sharing at this layer — see §9 and §10 for the
service logic and §13.5 for the audit trail these endpoints leave. The frozen
`CodeIsReadOnly`/`isReadOnly` error (§2.8) is now actually emitted: a
read-only recipient's `PUT`/`DELETE` on a shared item is rejected with
**403 `isReadOnly`** by the ordinary item-write path (`itemPutContent`/
`itemDelete` → `service.Items.Put`/`Delete` → `access.canWriteItem`, §9.2),
not by a separate sharing-specific code path.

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
- **`jopItem` (delta-with-items).** When the `feature.delta_with_items`
  toggle is on (`Delta.withItems`, default on — see §6), `Delta.Changes`
  routes to `buildPageWithItems` and inlines each changed item's content into
  the `DeltaItem.JopItem` field, so an up-to-date client applies the page
  directly and skips the per-item content GET a plain delta would force. Three
  invariants make this wire-safe:

  - **Per-page key presence is the mode switch.** A Joplin client decides
    whether a page is "with items" by whether the `jopItem` *key is present*
    on its entries. So the field is all-or-nothing per page: when the feature
    is **off**, `JopItem` is nil and `omitempty` drops the key from every
    entry (a byte-identical classic page from `buildPage`); when **on**,
    *every* entry carries the key — a JSON object for a jop-typed create/update,
    explicit JSON `null` for raw blobs (`.resource/*`, `info.json`) and for
    deletes (the client checks `isDeleted` before reading it). `jsonNull` is
    the sentinel used for the null case so the key is still emitted.
  - **The `jopItem` object mirrors the client's own `unserialize`.**
    `loadContent` reads the item's content once per page and runs
    `serial.BuildJopItem` (§4's `internal/serial` entry, verified against the
    real client), caching the result so the byte-budget rebuild loop never
    re-reads or re-parses.
  - **A byte budget bounds each page, preserving cursor semantics.** Inlining
    content makes pages large, so `buildPageWithItems` sums the serialized
    `jopItem` sizes and, if they exceed `maxBytes`
    (`delta_max_response_bytes`, default 4 MiB), **halves the raw-change
    prefix in memory and rebuilds** from the cache, repeating until it fits.
    The cursor is always set to the id of the last raw row of the prefix
    *actually used* (`raw[prefix-1].ID`), exactly as in the classic path — so
    truncating a page never re-serves a compressed-away or dropped row, and
    `has_more` is set (a truncated page always has more). The floor is one raw
    row: a single item larger than the budget still ships (the client would
    have had to download it individually anyway).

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

Noplin's server has no key material and never decrypts. When a client
encrypts an item, the serialized `.md` it uploads has `encryption_applied: 1`
and the ciphertext in `encryption_cipher_text`, with the routing props (`id`,
`parent_id`, `share_id`, `updated_time`, `type_`, …) still in plaintext (the
reduced `serializeForSync` shape, `FORMAT.md` §6). Noplin stores the bytes
verbatim, extracts `jop_encryption_applied` into its index, and serves them
back unchanged. `TestE2EEPassthrough` asserts the server stores opaque
ciphertext, flags every note encrypted, and never leaks the plaintext marker.

**Round 2 note:** the *legacy* web editor (`GET/POST /notes/{id}/edit`) still
refuses encrypted notes outright — that plaintext-only code path is
permanently retired for E2EE items, not extended. Instead, a **separate**
browser-side decrypt/re-encrypt path was added (`GET/POST /notes/{id}/raw`),
which lets the web UI view and edit E2EE notes without changing this
paragraph's invariant: the *server* still never decrypts anything, at rest or
in transit. See §11.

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
| `CodeIsReadOnly` | `isReadOnly` | 403, a read-only share recipient's write rejected by `access.canWriteItem` (§9.2) |

`mapServiceErr` translates the service layer's sentinel errors into these wire
errors, keeping the HTTP-status/`code` policy in one place. Unknown/internal
errors become an opaque **500** with a generic message and a server-side log
line, so implementation detail never leaks to clients.

---

## 3. Data model

Schema lives in `internal/db/migrations/{sqlite,postgres,mysql}/0001_init.sql`
(base schema) plus three Round-2 migrations, `0002_sharing.sql` (§3.8-3.10),
`0003_twofa.sql` (§3.14-3.15 and the `users` 2FA columns), and
`0004_platform.sql` (§3.11-3.13 and the `users` quota columns), and one
Round-3 migration, `0005_item_parent_index.sql` (an index on
`items.jop_parent_id` backing the scoped-export subtree walk, §11.6),
`0006_totp_replay.sql` (the `users.last_totp_step` replay guard),
`0007_branding.sql` (§3.16), `0008_branding_gallery.sql` (the multi-slot
branding blobs, §17), the July-2026 sharing-batch migration
`0009_sharing_and_account_policy.sql` (the `users.must_change_password` /
`users.max_note_width` columns, the `shares.password_plain` /
`allow_recipient_publish` / `allow_anonymous_edit` columns, and the new
`share_edit_backups` table — see §18), and its follow-on
`0010_share_suspend.sql` (the `shares.suspended` pause flag — see §18.7) —
each present, in parallel, under all three dialect directories (§8.2). Go structs in `internal/model/model.go`. All `*_time` columns are **unix milliseconds** on
every backend (stored as `INTEGER` on SQLite, `BIGINT` on Postgres/MySQL —
never a native timestamp type, so the Go code always scans `int64`; see §8.4).

### 3.1 `users`
`id` (32-hex), `email` (unique, case-insensitive — `COLLATE NOCASE` on
SQLite, `CITEXT` on Postgres, `COLLATE utf8mb4_general_ci` on MySQL, so `A@x`
and `a@x` are always the same account regardless of backend), `password_hash`
(bcrypt cost 12), `full_name`, `is_admin`, `enabled`, `max_item_size`
(per-user upload cap in bytes, 0 = unlimited), `created_time`, `updated_time`.
Disabled users fail login identically to unknown emails.

Round 2 added five columns (migrations `0003_twofa.sql`, `0004_platform.sql`):

- **`totp_secret`** (TEXT, `""` = none) — the TOTP secret, AES-256-GCM
  encrypted at rest (base64 nonce+ciphertext); the raw secret is never
  persisted. See §12.
- **`totp_enabled`** (bool) — set once the user confirms a code during
  enrollment.
- **`totp_required`** (bool) — an admin-set flag forcing enrollment; combined
  with `!totp_enabled` it drives the forced-enrollment redirect in
  `web.Handler.authed` (§4, `internal/web/web.go`).
- **`max_total_size`** (bigint, 0 = unlimited) — per-user storage quota
  ceiling, admin-settable.
- **`must_change_password`** (bool, `0009`) — set on an admin-issued temporary
  password; the `authed` middleware confines the user to `/account/password`
  and `service.Auth.Login` refuses sync-API session minting until it clears
  (§18.4).
- **`max_note_width`** (int, px, `0` = use the system default; `0009`) — the
  user's preferred note text width, honored only while the admin allows
  per-user overrides (§18.6).
- **`total_size`** (bigint) — a **maintained running counter** of the user's
  owned items' `content_size`, not computed on demand. See §13.3.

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

### 3.8 `user_items` (Round 2 — `0002_sharing.sql`)

`id` (autoincrement PK), `user_id`, `item_id`, `created_time`, `updated_time`;
`UNIQUE (user_id, item_id)`, indexed on `item_id`. **A user "has" an item iff
a `user_items` row exists for them.** Every item read path (stat, content,
delta re-resolution, prefix/children listing — all in
`internal/store/sqldb/items.go`) joins through `user_items` on
`(item_id, user_id)`, so "can this user see this item" collapses to one
indexed join regardless of how many folders/shares/recipients are involved,
instead of every read path re-deriving visibility from share membership. See
§9 for how rows are created/removed and the reconciler that keeps them
correct.

### 3.9 `shares`

`id`, `owner_id`, `item_id`, `type` (`1` = note publish, `3` = folder share,
`100` = web-only single-note user share [`model.ShareNoteUser`, a Noplin
extension deliberately far outside Joplin's range that must NEVER reach the
sync wire — §18.1]; Noplin's `ShareType` enum is not contiguous, mirroring the
official Joplin Server's numbering for `1`/`3` so the wire shape is familiar,
though Noplin needn't match it byte-for-byte since sharing wasn't part of
Round 1's frozen wire surface), `folder_id`, `note_id`, `master_key_id`,
`recursive`, `password_hash` (bcrypt, `""` = no password — publish links
only), `expires_time` (unix-ms, `0` = never — publish links only),
`password_plain` (`0009`; the publish password kept for the web owner's later
reveal — set only on web publishes, empty otherwise — **sealed at rest with
the server key** (`enc:` prefix, AES-GCM via the injected `SecretSealer`, the
same mechanism used for the SMTP password), so it is never stored as at-rest
cleartext; legacy cleartext rows are read transparently and re-sealed on the
next publish; §18.5), `allow_recipient_publish` (`0009`; folder-share opt-in,
§18.2), `allow_anonymous_edit` (`0009`; publish-link opt-in, §18.3),
`suspended` (`0010`; owner-set pause flag, default `0`/active — a suspended
type-1 or type-100 share is denied at read time as if it did not exist,
§18.7), `created_time`, `updated_time`. `master_key_id` is the id of the E2EE master
key protecting a shared *encrypted* folder (empty for unencrypted folders); it
is set when the folder share is created (`POST /api/shares` carries it, and the
web share button reads it from the folder's props tail) and is what tells the
invite path a sealed recipient key is required (§11.5). One `shares` row per
shared folder or published note; `items.jop_share_id` on every item under a
folder share points back at this row's `id`. See §10 for the service layer.

### 3.10 `share_users`

`id`, `share_id` (FK → `shares`), `user_id` (the recipient), `status` (`0`
waiting, `1` accepted, `2` rejected), `master_key` (the folder's E2EE key,
sealed to the recipient's public key client-side — the server stores and
relays this opaque blob but never reads or generates it; the browser sealing
that populates it, and the owner's re-seal repair, are described in §11.5),
`can_write` (a Noplin
extension, not part of the official protocol — the server-enforced read-only
flag), `created_time`, `updated_time`. One row per (share, recipient) pair.
Type-100 (single-note user share) rows also live here, keyed to a type-100
`shares` row; they carry no `master_key` and never yield `user_items` grants.

### 3.10a `share_edit_backups` (`0009`)

`share_id` (PK → a type-1 publish share), `body` (the note's full serialized
content — BLOB/BYTEA/LONGBLOB, binary-safe), `source_updated_time`, and
`created_time`. The one-slot pre-anonymous-edit undo snapshot: at most one row
per publish share, holding the last owner-authored body so the owner can
restore after anonymous edits (§18.3). Deleted with its share (and when the
note itself is deleted, via `Items.Delete`).

### 3.11 `settings`

`skey` (PK), `svalue`, `updated_time`. A present row's value overrides the
matching config default; absence means "use config". See §13.1.

### 3.12 `audit_log`

`id` (autoincrement PK), `actor_user_id`, `actor_email`, `action`, `target`,
`detail`, `ip`, `created_time`; indexed on `created_time`, `actor_user_id`,
`action`. Append-only in normal operation (the one exception is the admin
audit trim, which archives-then-deletes old rows — §13.5), keyset-paginated
by `id` (`before` cursor). See §13.5.

### 3.13 `key_values`

A small generic `(key TEXT PRIMARY KEY, value TEXT)` table. Round 2's only
consumer is the share reconciler's persisted cursor,
`key_values["share_sync.cursor"]` — see §9.3.

### 3.14 `password_reset_tokens`

`id`, `user_id`, `token_hash` (SHA-256 of the raw token — a fast hash is fine
here because the token itself, not a user-chosen secret, carries the entropy:
32 random bytes), `expires_time` (created + 1h), `used` (bool), `created_time`.
Issuing a new token deletes all prior ones for that user first, so at most one
is ever live. See §12.7 (email/password-reset flow).

### 3.15 `recovery_codes`

`id`, `user_id`, `code_hash` (bcrypt cost 10 — lower than the password cost
of 12, deliberately: these are high-entropy 40-bit random codes, not
user-chosen secrets, so a lighter cost is enough to slow brute force while
keeping login-time verification cheap), `used` (bool, one-time consumption),
`created_time`. 10 codes are generated at 2FA-enable time and shown once;
`Disable`/`AdminReset` delete all of a user's codes. See §12.

### 3.16 `setting_blobs` (Round 4 — `0007_branding.sql`)

`skey` (PK, e.g. `"branding.logo"`/`"branding.favicon"`), `mime`, `content`
(binary — `BLOB` on SQLite/Postgres, `MEDIUMBLOB` on MySQL since its plain
`BLOB` caps out at 64 KiB, too small for a 512 KiB logo), `updated_time`. A
sibling to `settings` (§3.11) for values that don't fit a `TEXT` column: an
admin-uploaded logo/favicon. See §17.1.

---

## 4. Per-file reference

### `cmd/noplin` — the binary and CLI

- **`main.go`** — Entry point and subcommand dispatch (`serve`, `migrate`,
  `user`, `backup`, `export`, `import`, `version`). Holds the `usage` text and
  the build-stamped `version` var (`-ldflags "-X main.version=…"`). Unknown
  command or missing args exit 2; a returned error exits 1.
- **`serve.go`** — Wires the whole server. Loads config, opens the DB, runs
  migrations, builds the sqlite store, installs a SIGINT/SIGTERM cancel
  context, starts the backup scheduler (sqlite driver only) and always starts
  the hourly retention loop, then mounts `/api/` (`api.New`) and, if enabled,
  `/` (`web.New`) on a root mux and serves with a 15 s read-header timeout and
  a 15 s graceful-shutdown budget. **Gotcha:** `backupNow` is a single closure
  used *both* as the scheduler's job and the web UI's "backup now" button; it's
  `nil` only when the driver isn't sqlite, which is exactly how the web layer
  decides to hide the backup page — `[backup] enabled` no longer gates it,
  because that flag only governs *scheduled* runs and is read live:
  `ScheduleLoop`'s provider layers the `backup.*` settings keys over the
  config-file defaults (§13.1), so an admin toggles scheduling without a
  restart. The runner closure also persists each attempt's outcome to
  `backup.last_run_ms`/`backup.last_status` (best-effort — a settings-write
  failure never fails the backup) for the admin and account pages.
  `ReadHeaderTimeout` is set but no full read/write
  timeout, because sync uploads can legitimately be large and slow.
- **`user.go`** — `noplin user add|list|enable|disable|reset-password`.
  `bcryptCost = 12` (kept identical to the web UI's cost so hashes are
  interchangeable). Passwords come from `--password` or `$NOPLIN_PASSWORD`.
  `openStore` here also runs migrations, so the CLI works against a fresh DB.
- **`backup.go`** — `noplin backup` runs one snapshot + prune and prints the
  path; same logic as the scheduled job, exposed for cron. `--dir` and
  `--no-gzip` override config.
- **`jex.go`** — `noplin export`/`import` for JEX archives, streaming to/from a
  file or `-` (stdout/stdin). Import accepts `--mode`
  (`additive`/`overwrite`/`merge-newest`/`backup-wins`/`local-wins`); overwrite
  requires `--confirm` matching `--email` and wipes owned data first via
  `service.AccountData`. Additive remaps every id (safe to repeat). Prints a
  per-type summary plus skipped entries to stderr.
- **`user.go` `wipe-data`** — deletes all owned items and shares for an account
  (`--confirm` must match `--email`); keeps the user row, password, 2FA and
  sessions.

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

### `internal/db` — connection pools, dialect dispatch, and migrations

See §8 for the full multi-database design; this is the file-level summary.

- **`db.go`** — `Open(cfg)` dispatches on `cfg.DB.Driver` to `OpenSQLite`,
  `openPostgres`, or `openMySQL`, returning a `*DB{Writer, Reader, Path,
  Dialect}`. SQLite opens **two pools** against the same file: `Writer`
  (`SetMaxOpenConns(1)`, `_txlock=immediate`) and `Reader`
  (`SetMaxOpenConns(8)`), with shared pragmas `busy_timeout=5000`,
  `journal_mode=WAL`, `foreign_keys=1`, `synchronous=NORMAL`; the file is
  `chmod`ed `0600` after open regardless of umask (it holds password hashes
  and note content). Postgres/MySQL are true multi-writer servers, so
  `Writer`/`Reader` are the **same** `*sql.DB` pool, sized by `cfg.DB.MaxConns`.
  `openMySQL` additionally parses and validates the DSN (§8.1). **Gotcha
  (SQLite only):** all writes must go through `Writer` and all reads through
  `Reader`; mixing them defeats the single-writer invariant that the
  lock/delta atomicity depends on. `Close()` is dedup-aware so it doesn't
  double-close a shared Postgres/MySQL pool.
- **`migrate.go`** — Embeds all three dialects'
  `migrations/{sqlite,postgres,mysql}/*.sql` (Round 1 had a single
  `migrations/` directory; Round 2 split it three ways, one set per dialect,
  loaded by `Dialect.Name()`), parses `<version>_<name>.sql`, sorts, rejects
  duplicate versions, and applies each unapplied migration in its own
  transaction with a `schema_migrations` bookkeeping row (whose own DDL is
  also dialect-specific — `schemaMigrationsDDL(dialectName)`). The
  `schema_migrations` table itself and the applied-set query run directly on
  `Writer` (outside a migration tx).
- **`migrations/{sqlite,postgres,mysql}/0001_init.sql`** — the base schema
  (§3.1-3.7), one file per dialect, differing only in column types (booleans,
  blob, autoincrement, case-insensitive email) — see §8.2.
- **`migrations/{sqlite,postgres,mysql}/0002_sharing.sql`** — `user_items`,
  `shares`, `share_users` (§3.8-3.10).
- **`migrations/{sqlite,postgres,mysql}/0003_twofa.sql`** — the `users`
  2FA columns, `password_reset_tokens`, `recovery_codes` (§3.1, §3.14-3.15).
- **`migrations/{sqlite,postgres,mysql}/0004_platform.sql`** — the `users`
  quota columns, `settings`, `audit_log`, `key_values` (§3.1, §3.11-3.13).
- **`migrations/{sqlite,postgres,mysql}/0005_item_parent_index.sql`** (Round 3)
  — an index on `items(jop_parent_id)` backing `ItemMetasByJopParent`, the
  parent-filtered listing the scoped JEX export's subtree walk uses (§11.6).

### `internal/store` — persistence interface

- **`store.go`** — Defines `Q` (the query set, usable on the read pool or
  inside a write tx) and `Store` (`Read() Q`, `WriteTx(fn)`, `Close`). Lookup
  methods return `(nil, nil)` on no-match. `ErrDuplicate` is the
  backend-neutral unique-violation sentinel. **Doc gotcha:** the package
  comment still says "The SQLite implementation lives in store/sqlite" — that
  package no longer exists; the (now three-backend) implementation is
  `internal/store/sqldb` (below). Worth fixing the comment.

### `internal/store/dialect` — the per-backend SQL seam (Round 2)

One file per backend (`sqlite.go`, `postgres.go`, `mysql.go`), each a
zero-size struct implementing:

```go
type Dialect interface {
    Name() string
    Rebind(query string) string
    Upsert(table string, insertCols, conflictCols, updateCols []string) string
    InsertIgnore(table string, cols, conflictCols []string) string
    EmptyBlob() string
    ForUpdate() string
    IsUniqueViolation(err error) bool
    IsRetryable(err error) bool
}
```

`dialect.go` declares the interface; see §8.3 for what each method does per
backend. This is the seam that makes `internal/store/sqldb` backend-agnostic:
every query is written **once**, in canonical `?`-placeholder form, and a
`Dialect` renders the handful of fragments (placeholder syntax, upsert,
empty-blob literal, row locking) and classifies driver errors that actually
differ between SQLite/Postgres/MySQL.

### `internal/store/sqldb` — the dialect-agnostic store implementation (Round 2, replaces `internal/store/sqlite`)

- **`store.go`** — `Store{d *db.DB}`, `New(d)`; `Read()` builds a `queries`
  bound to `d.Reader`; `WriteTx` is the retry loop described in §8.3 (up to 3
  attempts, gated on `Dialect.IsRetryable`, no backoff). `queries` wraps a
  `dbtx` (`*sql.DB` or `*sql.Tx`) plus the dialect and a `*sync.Map`
  per-canonical-query rebind cache (`q.rebind(canonical)` — memoized, since
  `Dialect.Rebind` is otherwise a small allocation on every call).
- **`items.go`** — Item CRUD, access-scoped through a `JOIN user_items ON
  ui.item_id = items.id AND ui.user_id = ?` on every read (§9.1).
  **Gotcha:** `itemMetaCols` selects an `EmptyBlob()`-templated `%EMPTYBLOB%
  AS content` (`X''`/`''::bytea`/`_binary ''` depending on dialect) so "meta"
  queries scan into the same `model.Item` struct without loading potentially
  large blobs; only `ItemByName`/`ItemByJopID` load real content.
  `ItemMetasByPrefix` uses `LIKE ? ESCAPE '!'` with `escapeLike` neutralizing
  `%`/`_`/`!` — `!`, not the more conventional `\`, because backslash is
  MySQL's default string-literal escape character, so `!` is the one escape
  char that's portable verbatim across all three dialects. **Round 3
  addition:** `ItemMetasByJopParent(userID, parentJopID)` — a
  `user_items`-scoped listing of a folder's direct children by
  `jop_parent_id`, backed by the `0005` index, which the scoped-export subtree
  BFS walks (§11.6).
- **`changes.go`** — Change insert/lookup/paging and
  `PruneSupersededChanges` (the correlated-subquery delete described in
  §3.7), plus (Round 2) `ChangesAfterGlobal` for the share reconciler (§9.3),
  which pages the change log without a `user_id` filter.
- **`locks.go`** — `Locks` (active-since filter), `UpsertLock` (the
  `Dialect.Upsert`-rendered insert-or-refresh keyed on the composite PK,
  preserving `id`), `DeleteLock`, `DeleteLocksBefore`.
- **`users.go`, `sessions.go`** — Straightforward CRUD with `sql.ErrNoRows` →
  `(nil, nil)`; `users.go` adds (Round 2) `AddUserTotalSize` (the quota
  running-counter update, §13.3).
- **`shares.go`, `share_users.go`, `user_items.go`** (Round 2) — back
  `service.Shares` (§10.1) and the reconciler (§9.3): share/share_users CRUD,
  `CreateUserItem`/`DeleteUserItem` (both idempotent — `InsertIgnore`-based
  create, a reported-`deleted`-bool delete), `UserIDsByItem`.
- **`settings.go`, `audit.go`, `keyvalues.go`, `twofa.go`** (Round 2) — back
  `internal/settings` (§13.1), `internal/audit` (§13.5), the reconciler's
  cursor (§9.3), and 2FA/recovery-code/password-reset-token storage (§12).
- **`conformance_test.go`** — wires the shared `internal/store/storetest`
  suite (§5's testing-layer table) against all three backends; see §8.5.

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
  of a valid tail (see §14).
- **`jopitem.go`** (Round 3) — `BuildJopItem(content)`, which reproduces
  **exactly** what the Joplin client's `BaseItem.unserialize` returns for a
  serialized item, as a JSON-marshalable `map[string]any`. This is the payload
  the delta-with-items path inlines (§2.4), and the client consumes it with no
  fallback, so the value *types* must match the client after JSON marshaling.
  It transcribes the client's per-`type_` field-type schema (INT/NUMERIC/TEXT
  columns, the `latitude`/`longitude`/`altitude` `toFixed` string coercions,
  the `title_diff`/`body_diff` JSON fields, unknown-field dropping) from the
  pinned 3.6.2 `@joplin/lib`. **Notable correction:** the four ISO timestamp
  fields come out as *numbers* (epoch-ms), not strings — those columns are
  declared INT, so `unserialize_format` runs the parsed string back through
  `formatValue(INT)`; `testdata/FORMAT.md` and the serial fixtures' older
  claim of strings was wrong and is now fixed. This is proven live against the
  real `BaseItem.unserialize` by `testdata/jopitem/oracle.mjs` (§5).

### `internal/service` — domain logic (the single write path)

- **`errors.go`** — Sentinel errors (`ErrMalformed`, `ErrTooLarge`,
  `ErrResyncRequired`, `ErrHasExclusiveLock`, `ErrHasSyncLock`,
  `ErrInvalidLock`, `ErrBadCredentials`, and Round 2's `ErrReadOnlyItem`
  (§9.2), `ErrQuotaExceeded` (§13.3), `ErrShareNotAllowed`/`ErrForbidden`/
  `ErrNotFound` (§10.1)) that the API maps to HTTP status/codes. Also the
  package doc.
- **`items.go`** — **The single write path.** `Save` validates the name
  (non-empty, ≤512 bytes, no NUL, no leading `/`, no `..`), enforces
  `user.MaxItemSize`, and for `<32hex>.md` names extracts the `jop_*` fields
  via `serial.ExtractFields` (a parse failure is `ErrMalformed`). Then, in one
  `WriteTx`: look up the existing item by `(user, name)`; if absent, insert
  with a fresh id and `create` change (Round 2: also inserts the uploader's
  own `user_items` row — fan-out to other share members is left to the
  reconciler, §9.3); if present, checks `access.canWriteItem` (Round 2, §9.2 —
  returns `ErrReadOnlyItem` for a read-only recipient) and, if writable,
  updates in place (keeping the original id/created_time), charges the
  owner's storage quota for the size delta (Round 2, §13.3 — may return
  `ErrQuotaExceeded`), and records an `update` change **fanned out to the
  full audience** (owner + share owner + accepted recipients) so read-only
  viewers see edits too. `Delete` similarly removes the item, frees its
  owner's quota, drops its `user_items` rows, and records a `delete` change
  to the full audience, but is a **no-op for a missing item** (per protocol —
  deleting nothing succeeds). **Gotcha:** for `.md` items the serialized
  `share_id` wins over the `?share_id=` query param; the query param only
  sets `JopShareID` for non-`.md` blobs. Both mutation and its change row
  commit atomically or not at all — this is the invariant the whole sync feed
  rests on. **Round 2 addition:** `SetShareSyncNudge`/`SetDefaultQuota` wire
  in the reconciler nudge channel (§9.3) and the quota provider (§13.3).
- **`delta.go`** — `Delta.Changes` and the page shaping described in §2.4,
  including `compressChanges`/`mergeChangeType`, the classic `buildPage`, and
  the delta-with-items `buildPageWithItems`/`loadContent` (jopItem inlining,
  per-page key-presence contract, and the byte-budget prefix-halving loop).
  `SetWithItems` installs the runtime toggle (§6); `SetMaxResponseBytes` sets
  the per-page budget. `defaultLimit` from config, `maxLimit` hard-capped at
  1000.
- **`locks.go`** — `Locks.Acquire`/`Release`/`List` and validation, per §2.5.
  All of `Acquire` runs in a single `WriteTx` for atomic conflict-check +
  upsert.
- **`auth.go`** — `Login` (bcrypt verify → create session; web sessions also
  get a CSRF token), `SessionUser` (resolve id → enabled user, checking kind
  and `created_time + TTL`), `Logout`. Unknown email and disabled account fail
  identically to a wrong password: the miss branch compares against
  `timingDummyHash`, a real bcrypt hash precomputed at startup, so both paths
  pay the same hashing cost and account existence can't be probed via timing.
- **`retention.go`** — `RunOnce` (prune superseded changes + expired sessions
  in one tx, then log counts) and `Schedule` (ticker loop, default 1h, errors
  logged not fatal).
- **`access.go`** (Round 2) — `canWriteItem(ctx, q, requesterID, item)`, the
  single write-authorization decision described in §9.2: owner always writes;
  a visible-but-unshared item fails closed; the share owner always writes; an
  accepted recipient writes iff `share_users.can_write`. There is no
  companion "canRead" — a caller only reaches an item at all through the
  `user_items`-joined read path (§9.1), so read access is already proven by
  that point.
- **`shares.go`** (Round 2, extended in Round 3) — `Shares`, the
  sharing/publishing control plane (§10.1): `CreateFolderShare` (Round 3: now
  takes and persists a `masterKeyID`, idempotent-updating it on re-share, never
  clobbering with an empty value), `PublishNote`, `DeleteShare`,
  `AddRecipient` (persists the sealed `masterKey`), `Respond`, `Leave`,
  `RemoveShareUser`, `SetRecipientMasterKey` (Round 3 — the owner-only re-seal
  that stores a sealed key onto an existing recipient), `SharesFor`,
  `Recipients`, `IncomingInvitations`, `ShareInfoByJopID`, `PublicNoteShare`,
  and `PublicKeyForEmail` (Round 3: now returns a `RecipientPpk`
  `{userID, ppkID, keySize, publicKey}` read from the recipient's `info.json`,
  where `ppkID` is the ppk's own id — the earlier version handed back the
  account id, which real clients then rejected when unsealing, §11.5).
- **`sharesync.go`** (Round 2) — `ShareSync`, the fan-out reconciler (§9.3):
  `RunOnce`, `reconcileItem`, `checkForMissingUserItems`, `Schedule`,
  `Nudge()`.
- **`changes.go`** (Round 2) — `recordChange`/`audienceForShare`, the
  audience-fan-out helper `items.go` and `sharesync.go` both call to write one
  `changes` row per user who should see a given mutation.
- **`twofa.go`** (Round 2) — `TwoFA`, the 2FA service (§12.2): `Setup`,
  `PendingEnrollment`, `Enable` (verifies + generates recovery codes),
  `Disable`, `AdminReset`, `SetRequired`, `VerifyLogin` (TOTP first, then
  unused recovery codes, case/dash-insensitive).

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
  unparseable header skips the check (backward compatible). (Round 2: the
  login limiter here and the audit log both resolve the client IP through
  `clientip.Trust`, §13.6, instead of raw header parsing.)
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
  service-error → wire-error translation, including (Round 2)
  `service.ErrReadOnlyItem` → **403 `isReadOnly`** and
  `service.ErrQuotaExceeded` → **413**. Content GET sets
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
- **`shares.go`** (Round 2, wire fixes in Round 3) — the real `GET/POST
  /api/shares`, `/api/shares/{id}`, `/api/shares/{id}/users`,
  `/api/share_users` and `/api/users/{email}/public_key` handlers described in
  §2's endpoint table. Thin: request parsing/JSON shaping only, all
  authorization and mutation logic lives in `service.Shares` (§10.1) and
  `service.canWriteItem` (§9.2). Round 3 corrected two wire bugs that made
  real clients unable to use encrypted shares: `POST /api/shares` now accepts
  and persists `master_key_id` (and `toShareJSON` echoes it back), and
  `handleUserPublicKey` returns the recipient's **ppk** `{id, keySize,
  publicKey}` — the ppk's own id, not the account id it previously returned
  (which clients then rejected when unsealing, §11.5).
- **`limiter.go`** — Per-IP fixed-window login limiter, now resolving the
  client IP through `clientip.Trust` (§13.6) instead of raw header
  precedence. `newLoginLimiter(max, window)` genuinely uses both arguments
  (Round 2 fix — Round 1's version ignored the second/duration argument and
  hardcoded 15 minutes; see §14 item 5); `api.New` feeds it
  `cfg.Security.LoginMaxAttempts`/`cfg.LoginWindow()`.

### `internal/mathext` — LaTeX math as a goldmark extension (Round 4)

See §15 for the full design. In short: `mathext.New()` (`mathext.go`) adds an
inline parser (`$...$`/`$$...$$`, triggered on `$`, with currency/code-span
disambiguation so `$5 and $6` and `` `$x$` `` don't become equations) and a
block parser (`\begin{env}...\end{env}` and multi-line `$$` fences, triggered
on `$`/`\`) to a goldmark pipeline; both hand their captured TeX to
`safeMathML` (`mathml.go`), which calls `github.com/wyatt915/treeblood` and
then **re-serializes its output from scratch** through an element/attribute
allowlist (`allowedElements`/`allowedAttrs`) rather than trusting anything
TreeBlood wrote — TreeBlood's own output is not safe to embed as-is (its doc
comment enumerates the concrete injection vectors verified against v0.1.16:
unescaped `\text{}`/`\color{}` arguments, raw `<`/`>` from `\ce{}`). Anything
that fails to parse, exceeds `maxTeXBytes`/`maxMathMLBytes`/`maxMathMLDepth`,
or isn't on the allowlist falls back to the escaped TeX source in a
`<code class="math-fallback">` span rather than ever emitting partial or
unsanitized markup — a fail-closed design, not fail-open.

### `internal/svgclean` — SVG upload sanitization (Round 4)

See §17 for how the branding upload path uses this. `Clean(in, maxLen)` is a
strict re-serializer, not a blocklist filter: it decodes the input with Go's
`encoding/xml` `Decoder`, rejects a `DOCTYPE` (or any other markup
declaration) and anything whose root element isn't a single well-formed
`<svg>`, then writes out only elements/attributes it explicitly recognizes.
Dropped outright (with their entire subtree): `<script>`, `<foreignObject>`
(arbitrary foreign-namespace embedded content), `<style>` (a CSS injection
vector `<script>`-style filtering alone would miss). Stripped from surviving
elements: any `on*` event-handler attribute (checked case-insensitively, any
namespace prefix — `isHrefAttr` treats *any* prefixed `href` as href-like,
since an ancestor could remap a made-up prefix to the xlink namespace via
`xmlns:evil="...xlink"` and make `evil:href` a real reference), any inline
`style=""` attribute, and any `href`/`xlink:href` value that is neither a
same-document `#fragment` reference nor (for `<use>`/`<image>` specifically)
an inline raster `data:image/...` URI — closing off both an external
resource reference and a SMIL `<animate attributeName="href">` trick that
would retarget a reference or reintroduce `style` after the static checks
ran. The two bundled defaults
(`static/branding/default-logo.svg`, `default-favicon.svg`) don't need
cleaning (they're first-party), but every admin-uploaded SVG goes through
this unconditionally before it's stored.

### `internal/web` — the server-rendered web UI (a first-class sync client)

Every note/notebook mutation goes through `service.Items`, so browser edits
record change rows and sync to Joplin apps like any other client.

- **`web.go`** — `Handler`, route table, embedded templates/static assets
  (`go:embed`), template parsing (each page composed with `layout.html`; a
  `dict` func supports the recursive folder-tree template), rendering
  (buffered so a template error doesn't emit a half-page), markdown rendering
  (goldmark GFM plus `mathext.New()` and `goldmark-highlighting`, §15 —
  **unsafe HTML renderer deliberately off**, raw HTML is escaped), CSRF/
  same-origin machinery, flash cookies, and per-response security headers
  (`Content-Security-Policy` self-only + `data:` images; `X-Content-Type-
  Options`, `X-Frame-Options: DENY`). **Round 4:** `style-src` keeps
  `'unsafe-inline'`, but the reason changed — EasyMDE is gone, and the live-
  preview editor (§16) is what now injects structural `<style>` content and
  inline `style=""` attributes at runtime (CodeMirror's `style-mod`); math and
  syntax highlighting need no CSP relaxation at all, since both render as
  plain class-carrying markup (§15). Also registers `GET /css/chroma.css`
  (`chroma.go`) and the `/branding/*` + `/favicon.ico` routes (`branding.go`,
  §17). `authed` requires a valid **web-kind** session and enforces CSRF on
  non-GET; `adminOnly` adds an `IsAdmin` check. **Gotcha:** CSRF is
  origin/referer host match (against `base_url`'s host) **plus** a
  constant-time token compare; the login POST has no session yet so only the
  origin check applies.
- **`chroma.go`** (Round 4) — generates the syntax-highlighting stylesheet
  once at startup from a fixed chroma style (`github`) via
  `chromahtml.WithClasses`, cached as both a string (inlined into
  `public_share.html` as a `template.CSS`) and a `[]byte` (served at
  `GET /css/chroma.css` for the authenticated UI, so it isn't duplicated
  per-response there). One style, one generation path, two consumers.
- **`branding.go`** (Round 4) — see §17 for the full design; in short,
  `GET /branding/logo`/`/branding/favicon`/`/favicon.ico` serve a stored
  `model.SettingBlob` (or an embedded default) with `ETag`/`Cache-Control`
  and their own `brandingAssetCSP = "default-src 'none'"` (a directly
  navigated SVG is its own browsing context, not just an `<img>`, so it gets
  a policy independent of the page CSP); `POST /admin/branding/{asset}` and
  `.../reset` (admin-only) validate, sniff, and — for anything that sniffs as
  XML/text — run the upload through `internal/svgclean` before storing it.
  `validateAppName` bounds the `branding.app_name` override to 64 runes and
  rejects control characters.
- **`auth.go`** — Login form/submit (sets an `HttpOnly`, `SameSite=Lax`,
  optionally `Secure` session cookie) and logout (clears it). Login verifies
  same-origin and the rate limiter before checking credentials.
- **`notes.go`** — Notebook tree (`loadFolders`→`buildTree`), note listing
  (`notesInFolder`), and the view/edit/save/create/delete handlers plus
  notebook create. Titles are recovered by parsing each item's content with
  `serial.ParseDoc`. Saving an edit mutates the parsed `Doc` (title/body,
  bumping `updated_time`) and re-saves via `items.Save(jopID+".md", …)` — so the
  round-trip preserves unknown props. **Gotcha:** the *legacy* plaintext
  view/edit routes still refuse encrypted notes (`jop_encryption_applied`) —
  shown as a notice, no server-side keys — permanently; browser-side E2EE
  view/edit is a **separate** path (`e2ee.go`, §11), not an extension of this
  one. `normalizeBody` strips CRLF so stored bodies are LF-only, matching the
  serializer. Also sets `Published`/`FolderShared`/`FolderRecipients` per note
  (via `service.Shares.ShareInfoByJopID`) so `notebooks.html`/`note.html` can
  render the 🌐/👥 sharing status badges (§10). **Round 4:** `sidebarFor`
  loads the folder tree for the persistent notebooks sidebar shared by
  `/notebooks`, note view, and note edit (`sidebarData{Tree, SelectedID}` via
  `renderWithSidebar` in `web.go`); on a load error it logs and returns `nil`
  rather than failing the page, so a sidebar problem never 500s a note view.
  `SharingOpen`/`HasPendingInvites` on the note-view data reopen the
  `<details class="sharing">`/`<details class="invitations">` panels
  (collapsed by default in `notebooks.html`/`note.html`) right after a share
  mutation redirects back with `?sharing=1`, or unconditionally when the
  viewer has a pending invitation to accept.
- **`docs.go`** — `buildNoteDoc`/`buildFolderDoc` construct fresh items whose
  prop tail replicates the **exact key order** of
  `testdata/serialized/note_full.md` / `folder.md` (title/body are separate
  blocks). **Gotcha:** this fixed prop order is a Joplin-schema historical
  artifact (`FORMAT.md` §3), so these builders must be kept in lockstep with
  the fixtures; items get `source="noplin"` / `source_application=
  "com.curtisanalytical.noplin"` for visible provenance.
- **`admin.go`** — User admin (list/create/toggle-enabled/reset-password;
  can't disable yourself; `bcryptCost = 12` matching the CLI; the Created
  column renders through `formatTimeMS` in `times.go` — human-readable UTC,
  not raw epoch millis), the backup
  admin page (visible only when `backupNow != nil`, i.e. sqlite — even with
  scheduling disabled): "run now" invokes the injected backup closure and
  flashes the resulting path or error (audit `backup.run`), and
  `handleAdminBackupSchedule` validates-and-persists the four `backup.*`
  schedule keys as a unit (reject-not-clamp: any invalid field leaves every
  stored value untouched; audit `backup.schedule_change`).
  `backupScheduleInfo` is the single source of truth for schedule display —
  it resolves settings-over-config exactly like the scheduler's provider, so
  the pages show what the loop will do — shared by the admin page and the
  account page's read-only "Server backups" card, which must never receive
  `LastStatus` or `Dir` (times only). Also
  (Round 2) `handleAdminUserQuota` (set a user's `max_total_size`),
  `handleAdminUser2FAReset`/`handleAdminUser2FARequire` (§12.5).
- **`admin_platform.go`** (Round 2) — the settings dashboard
  (`handleAdminSettings`/`handleAdminSettingSet`, §13.1), the database health
  page (`handleAdminDatabase`/`handleAdminDatabaseMigrate`), and the audit
  log viewer (`handleAdminAudit`, keyset-paginated by `before` id, §13.5)
  plus `handleAdminAuditTrim` (archive-then-delete of old rows, §13.5).
- **`shares.go`** (Round 2, extended in Round 3) — the web-form share/publish
  handlers (`handleNotebookShare`, `handleShareInvite`, `handleShareUnshare`,
  `handleShareUserAccept/Reject/Leave/Remove`, `handleNotePublish`,
  `handleNoteUnpublish`); all redirect back with a flash message,
  authorization/state errors mapped by `shareError()` to friendly flashes.
  Thin wrapper over `service.Shares` (§10.1); all audit-record the action.
  Round 3 additions: `handleShareUserSetMasterKey`
  (`POST /share_users/{id}/master_key`, the owner "Send key" re-seal, audit
  `share.reseal`); `folderMasterKeyID` reads a root folder's `master_key_id`
  prop so a web-initiated share of an *unencrypted* E2EE folder carries its
  key id like a client-created share (encrypted folders' tails aren't readable
  server-side, so it yields `""` for them); `handleShareInvite` now accepts a
  browser-sealed `master_key`, **refuses** an invite to an encrypted share
  (`share.MasterKeyID != ""`) that arrives without one (the server backstop
  behind the browser's own block), shape-checks any sealed key with
  `validSealedOrReencryptedEntry`, and fires a best-effort
  `sendShareInviteEmail` goroutine when SMTP is on.
- **`public.go`** (Round 2) — the unauthenticated `/shares/{id}` publish page:
  not-found/expired/encrypted/locked/rendered states (§10.2), the
  password-unlock cookie (HMAC-SHA256 over `shareID‖PasswordHash`, keyed by a
  random per-process `unlockKey` — so it invalidates itself if the owner
  republishes with a new password), and `/shares/{id}/resource/{id}` blob
  serving. Uses a separate, tighter `publicCSP` (`default-src 'none'`, no
  `/static` dependency — the template inlines its own CSS). **Round 4:**
  `renderPublic` also populates `ChromaCSS` (inlined into the page's `<style>`
  — the CSP has no `style-src 'self'` to load an external sheet with) and
  `AppName`/`FaviconVersion` for the branding-aware footer/favicon (§17); the
  `publicCSP` constant itself is **unchanged** — math renders as plain MathML
  markup and highlighting as plain classed `<span>`s, so neither needed a
  script-src or style-src relaxation to work here (§15).
- **`e2ee.go`** (Round 2) — `GET/POST /notes/{id}/raw`, the browser-E2EE
  ciphertext/master-key relay described in §11.3. The only JED-aware Go code
  in the repo is a cheap `^JED\d\d` prefix sniff (`isEncryptedCipherText`) —
  everything else about the format is parsed client-side only.
- **`twofa_login.go`** (Round 2) — `GET/POST /login/2fa`, consuming the
  pending-2FA cookie set by `auth.go`'s `handleLogin` and completing the real
  session on a correct TOTP/recovery code (§12.3).
- **`account.go`** (Round 2) — self-service 2FA enroll/enable/disable
  (`POST /account/2fa/setup|enable|disable`), rendering the QR/secret and
  (once) the recovery codes.
- **`passwordreset.go`** (Round 2) — `GET/POST /forgot`, `GET/POST
  /reset/{token}` (§12.7): token issuance/hashing/expiry, single active
  token per user, enumeration-resistant responses, and full session
  revocation (`DeleteSessionsByUser`) on a successful reset.
- **`import.go`** — `GET/POST /import` and `POST /import/wipe`, the self-service
  web JEX import/restore surface: spools the upload to a private temp file,
  then calls `jex.ImportWithMode` into the caller's own account only. Modes
  match the CLI; overwrite and wipe require a server-side typed confirm equal
  to the caller's email. Wipe uses `service.AccountData.WipeOwnedData` (shares
  first, then owned items) under the same process-wide import semaphore.
- **Notebook delete / note move** — `POST /notebooks/{jopID}/delete` (typed
  confirm: notebook title or `DELETE`; full owned subtree via
  `AccountData.DeleteNotebookSubtree`) and `POST /notes/{jopID}/move`
  (reparent through `items.Save`, share stamps follow the destination folder).
- **`export.go`** (Round 3) — the web JEX export surface (§11.6):
  `GET /export` (scope picker with a pre-flight item/encrypted count per
  scope), `POST /export.jex` (server-streamed tar via `jex.ExportItems`, with
  a per-user one-at-a-time guard `acquireExport`/`releaseExport` and a
  `jex.export` audit record), plus the two browser-decrypted-export support
  endpoints `GET /export/manifest` (the item list + the account's still-
  encrypted master keys) and `GET /export/item` (raw bytes for one item, gated
  by a strict `exportItemNameRe` name allowlist — a `.md` item, a
  `.resource/<id>` blob, or exactly `info.json`). `scopeMetas` resolves the
  `mine`/`shared`/`notebook` scope to metas via the `internal/jex` scope
  helpers (§11.6). All reads are access-scoped to the caller.
- **`e2ee_keys.go`** (Round 3) — the key-blind endpoints the browser-side
  folder-share sealing uses (§11.5): `GET /e2ee/keys` (the caller's own ppk +
  master keys, verbatim from their `info.json`), `GET /e2ee/recipient_key`
  (a recipient's ppk, same shape as the sync API's `public_key`), and
  `POST /e2ee/master_keys` (surgically upserts one ciphertext-shaped
  master-key entry into the caller's *own* `info.json` through `items.Save` so
  it syncs — never creating `info.json`). `validSealedOrReencryptedEntry`
  shape-checks any entry the browser asks to store: a JSON object with a
  plausible id, a known `encryption_method`, and JSON-object (never plaintext)
  content.
- **`limiter.go`** — A copy of the API's per-IP login limiter, duplicated
  (not imported) to keep the web package self-contained; also now resolves
  the client IP through `clientip.Trust` (§13.6) rather than raw headers.
- **`templates/`** — `layout.html` (shell: nav, flash, `{{template "body"}}`,
  `site.css` + deferred `app.js`; **Round 4:** no longer wires up EasyMDE —
  the live-preview editor bundle is loaded from `app.js`/`app-e2ee.js`
  instead, §16), plus `login`, `login_2fa`, `notebooks`, `note`, `note_edit`,
  `admin_users`, `admin_backup`, `admin_settings` (Round 4: gained a Branding
  card, §17), `admin_database`, `admin_audit`, `account`, `twofa_codes`,
  `forgot`, `reset`, `import`, `export` (Round 3 — the scope picker and the
  browser decrypted-export panel), `error` — each composed with `layout.html`
  — and the deliberately **standalone** `public_share.html` (Round 2), which
  does *not* extend `layout.html` (no nav, no session, its own inline CSS,
  **Round 4:** now also inlines `ChromaCSS` and reads `AppName`/
  `FaviconVersion` for its footer credit and favicon link, §15/§17) since it's
  served to unauthenticated visitors under a tighter CSP. **Round 4:**
  `notebooks.html`/`note.html`/`note_edit.html` all `{{template "foldertree.html"
  ...}}` a new shared partial for the persistent sidebar (rather than each
  duplicating the recursive tree markup), and the sharing/invitations blocks
  in `notebooks.html`/`note.html` became `<details>` elements, collapsed by
  default (§4's `notes.go` covers what reopens them). Escaping is Go's
  `html/template` autoescaping; rendered note bodies are the only
  pre-sanitized `template.HTML`.
- **`static/`** — `site.css`, `app.js` (progressive enhancement: confirm
  dialogs and, **Round 4**, attaching `window.NoplinEditor` to the body
  textarea in place of EasyMDE; the UI works with JS off), `app-e2ee.js`
  (Round 2 — the E2EE UI controller, §11.3; Round 4: also attaches the
  live-preview editor and disarms its unsaved-changes guard via `markClean()`
  after a successful save), and the Round 3 controllers `app-share-e2ee.js`
  (the folder-share seal/re-seal/unseal flows, §11.5) and `app-export-e2ee.js`
  (the browser decrypted-export panel, §11.6). **`render.js`** (Round 4,
  `window.NoplinRender`, §15) is the shared client-side markdown pipeline —
  `marked` with inert math placeholders, sanitize, then Temml + highlight.js
  enhance the live DOM — used by `app-e2ee.js` for decrypted E2EE notes and by
  the live-preview editor's rendered widgets.
  Vendored libraries: `vendor/e2ee/noplin-e2ee.js` (Round 2, §11.1-11.2,
  extended in Round 3 with `encryptMasterKeyContent` (method 8 KeyV1) and
  `decryptResourceBlob` (method 9 FileV1 + legacy)); the Round 3
  `vendor/rsa/noplin-rsa.js` (a clean-room RSA/PPK implementation, §11.5) and
  `vendor/tar/` (`noplin-tar.js`, a clean-room USTAR writer, and
  `noplin-export-core.js`, the DOM-free export assembler, §11.6);
  `vendor/sjcl/` (legacy Joplin encryption-method decrypt support) and
  `vendor/marked/` (client-side markdown rendering for decrypted E2EE notes
  and the live-preview editor). **Round 4** removes `vendor/easymde/`
  entirely and adds `vendor/noplin-editor/` (the first-party CodeMirror 6
  bundle, built offline from `tools/noplin-editor` — see §16 and its
  `BUILD.md`), `vendor/temml/` (MIT, MathML-to-visual rendering for the
  client pipeline, ships one `.woff2` for glyphs the local system font
  doesn't cover), and `vendor/highlightjs/` (BSD-3-Clause, classes-only via
  its `github` theme, matching the server-side chroma style, §15). Every
  vendored directory carries a `VERSION` file recording its upstream release
  and license; there is still no runtime CDN dependency anywhere (the CSP
  forbids external hosts).

### `internal/backup` — SQLite snapshots

**Round 2 caveat:** this package is SQLite-specific end to end (`VACUUM INTO`
is not portable SQL). `cmd/noplin/serve.go` only wires it up when the driver
is sqlite (a non-sqlite driver logs a warning and skips it, which is what
hides the admin backup page), but the CLI `noplin backup` is unconditional
and fails at execution time against PostgreSQL/MySQL. Operationally: use the
external database's own backup tooling when not on SQLite. See README's
[Backups](README.md#backups) section.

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
  correct. **Operational note:** `serve.go` and `cmdBackup` run the snapshot
  on the *reader* pool (`d.Reader`) — safe under WAL — so the single writer
  connection is never blocked while a snapshot is taken.
- **`scheduler.go`** — `Runner` (mutex-guarded last-run `Status` for the web
  UI) plus the runtime-schedule machinery: `Schedule`
  (enabled/interval/anchor time-of-day), `ScheduleFromValues` (builds one
  from raw settings values — interval 1–744 hours or 1–31 days, anchor
  `"HH:MM"` defaulting to 02:00; a never-set value falls back to the config
  interval, honored even outside those bounds so pre-existing deployments
  keep working), `NextRun` (runs sit on a **deterministic grid**: a fixed
  2020-01-01 reference date at the anchor time plus whole multiples of the
  interval, so the schedule is restart-invariant — 6 h anchored at 03:00
  always fires at 03/09/15/21:00 — and a run missed while the server was
  down is skipped, never made up; grid arithmetic is absolute time, so a DST
  shift moves the wall-clock firing time by the offset change), and
  `ScheduleLoop` (replaces the old fixed-interval ticker: re-consults its
  `Schedule` provider at least every 30 s so an admin's change takes effect
  without a restart; a disabled schedule idles rather than exiting; the next
  run is computed from the current time *after* the job returns, so a run
  outlasting its interval never double-fires; errors logged, loop
  continues).

### `internal/jex` — JEX import/export

- **`export.go`** — Streams items as an uncompressed tar: each serialized item
  as `<jop_id>.md` (verbatim bytes) and each resource's blob as
  `resources/<jop_id>[.<file_extension>]`. A missing/unparseable resource blob
  is a warning, not a failure. `extRe` restricts the file-extension suffix to
  alphanumerics (defense in depth). Tar headers leave `Format` unset so
  `archive/tar` picks the narrowest USTAR-compatible encoding. **Round 3
  refactor:** the core is now `ExportItems(ctx, q, userID, metas, w,
  skipEncrypted)`, which packs a *caller-supplied* meta set and returns an
  `*ExportStats{Warnings, EncryptedSkipped}` — so the web scoped export (§11.6)
  can hand it a `mine`/`shared`/`notebook` subset and, with `skipEncrypted =
  true`, have E2EE items omitted-and-counted rather than shipped as
  undecryptable ciphertext. The whole-account CLI `Export` is now a thin
  wrapper that lists every meta and calls `ExportItems`.
- **`scope.go`** (Round 3) — the scope resolvers backing the web export
  (§11.6): `OwnedMetas`/`SharedMetas` (partition the account's metas by whether
  the user is the owner) and `SubtreeMetas(folderJopID)` — a BFS over
  `jop_parent_id` (via `ItemMetasByJopParent`, a `visited` set plus a
  `maxSubtreeDepth` cap guarding against cycles) that collects the folder and
  its descendant folders/notes, then a resource pass (32-hex ids scanned out of
  each note body, kept when they resolve to an accessible resource) and a tags
  pass (note_tags whose `note_id` is in the subtree, plus the tags they
  reference), deduped by jop id and deterministically ordered. All reads are
  access-scoped to the caller.
- **`import.go`** — Two-pass import (`Import` = additive; `ImportWithMode` for
  all modes). Pass 1 streams the tar once, buffering small `.md` entries in
  memory and spooling resource blobs to a temp dir. **Modes:**
  - `additive` — every archive id → fresh `NewID()` (safe to re-run).
  - `overwrite` / `merge-newest` / `backup-wins` / `local-wins` — preserve
    archive ids; never overwrite items the user does not own; conflict
    resolution uses the Joplin `updated_time` prop for merge-newest (ties →
    archive). Callers wipe before overwrite.
  `parent_id`/`note_id`/`tag_id`/`conflict_original_id` and in-body
  `:/`​`<id>` resource references follow the remap map; unresolved
  `parent_id` reparents to root; dangling note_tags are skipped;
  `share_id`/`is_shared` are always cleared; E2EE items stay encrypted.
  Order: folders → resources (+blobs) → notes → tags → note_tags. Writes go
  through `items.Save` (change log + quota).
- **`service/userdata.go`** — `WipeOwnedData` (owned shares via
  `Shares.DeleteShare`, leave recipient memberships, delete owned items via
  `Items.Delete`, zero `total_size`) and `DeleteNotebookSubtree` (BFS owned
  notes/folders, unshare folders, children-first delete).

---

## 5. Testing architecture

Seven layers as of Round 2 (Round 1 had five), from pure unit tests up to
real-client and multi-database end-to-end harnesses. Round 3 did not add a new
layer so much as extend two of them: three more **browser conformance
harnesses** (RSA/PPK sealing, the `jopItem` builder, and the decrypted JEX
export) that, like the E2EE one, oracle Noplin's JS against the *real* Joplin
libraries; and integration coverage for delta-with-items and encrypted
sharing. A recurring principle across all of them is to verify against real
Joplin output — the CLI's ciphertext, `@joplin/lib`'s `unserialize`,
`node-rsa`'s sealing, the `joplin` CLI's own JEX import — rather than settling
for self-consistency. **Round 4** adds unit coverage for the two new
sanitizers (`internal/mathext`, `internal/svgclean`, §15-§17) and one more
client conformance script (`testdata/render/`, run by `make test-render`).

**Unit tests (`go test ./...`).**
- `internal/config/config_test.go` — defaults valid, file+env layering,
  validation rejects bad values.
- `internal/db/db_test.go` — open + migrate is idempotent, per backend.
- `internal/store/storetest` + `internal/store/sqldb/conformance_test.go`
  (Round 2, replaces the old `internal/store/sqlite/sqlite_test.go`) — the
  same conformance suite (16 areas as of Round 4's `SettingBlobs` addition,
  §17.1) run against SQLite always, and Postgres/MySQL when
  `NOPLIN_TEST_POSTGRES_DSN`/`NOPLIN_TEST_MYSQL_DSN` are set (`make
  test-pg`/`make test-mysql`); see §8.5.
- `internal/service/retention_test.go` — `RunOnce` prunes the right rows;
  `Schedule` stops on context cancel.
- `internal/service/sharesync_test.go`, `shares_test.go` (Round 2) — the
  reconciler's fan-out/revoke/repair/idempotency behavior and the sharing
  service's authorization rules; see §9.3, §10.1.
- `internal/service/twofa_test.go`, `internal/twofa/twofa_test.go` (Round 2)
  — TOTP against the RFC 6238 test vector, skew window, encrypt/decrypt
  round-trip, recovery-code generation, key resolution/persistence; see §12.
- `internal/settings/settings_test.go`, `internal/setup/setup_test.go`,
  `internal/metrics/metrics_test.go`, `internal/clientip/clientip_test.go`
  (Round 2) — settings precedence/caching, bootstrap encryption round-trip
  and `Required()` branch coverage, metrics exposure and bearer-token guard,
  trusted-proxy IP resolution in both CIDR and count modes; see §13.
- `internal/backup/backup_test.go` — snapshot is openable, gzip variant,
  prune keeps newest and ignores unrelated files, snapshots while another
  connection holds the DB open, rapid-gzip succession, and same-second unique
  naming (exercising `uniqueBase`). SQLite-only, per §4's `internal/backup`
  caveat.
- `internal/jex/scope_test.go` (Round 3) — the export scope resolvers:
  owned/shared partitioning and the notebook subtree walk (descendants,
  referenced resources, tags, cycle guard); see §11.6.
- `internal/serial/jopitem_test.go` (Round 3) — `BuildJopItem` field typing
  and coercions, plus the `@joplin/lib` oracle test (below); see §2.4.
- `internal/web/export_test.go`, `e2ee_keys_test.go`, `shares_test.go`,
  `rsa_test.go`, `export_conformance_test.go` (Round 3) — the web export
  handlers and scope gating, the key-blind e2ee key endpoints and
  `validSealedOrReencryptedEntry` shape check, the encrypted-invite backstop,
  and the Node-backed RSA/export conformance shells (§11.5-11.6).
- `internal/mathext/mathext_test.go`, `markdown_test.go` (Round 4) — hostile
  TreeBlood input never reaches the page unsanitized (`TestSafeMathMLHostileInput`),
  `safeMathML` never panics on arbitrary input (`TestSafeMathMLNeverPanics`,
  fuzz-adjacent), the allowlist/fallback behavior, and the inline/display/
  `\begin{env}` delimiter parsing against the markdown structure it must
  leave untouched; see §15.1-15.2.
- `internal/svgclean/svgclean_test.go` (Round 4) — malformed/oversized/
  DOCTYPE-carrying input is rejected, `<script>`/`<foreignObject>`/`<style>`
  and event-handler/`style`/unsafe-`href` attributes are dropped, benign
  content and same-document `#fragment` references survive, and `Clean` is
  idempotent on its own output; see §17.3.
- `internal/web/render_test.go` (Round 4) — math and highlighting actually
  appear on the note view and public share page
  (`TestNoteViewRendersMathAndHighlighting`,
  `TestPublicShareRendersMathAndHighlighting`), hostile math input renders
  inert end-to-end through the real handler (`TestHostileMathIsInert`), and
  the `/css/chroma.css` route serves the generated stylesheet
  (`TestChromaCSSRoute`); see §15.
- `internal/web/branding_test.go` (Round 4) — default assets serve when
  nothing is uploaded, upload/serve/`ETag` round-trips, SVG uploads are
  actually sanitized (not just accepted), unknown/random-byte/oversized
  uploads are rejected, non-admins are forbidden, the app-name override
  applies, and reset restores the default; see §17.
- `internal/web/sidebar_test.go` (Round 4) — the persistent sidebar renders
  on note-centric pages and stays absent elsewhere, and selects the current
  folder; see §4's `notes.go`.
- `internal/web/shares_test.go` gained `TestSharePanelCollapsedByDefault`,
  `TestSharePanelReopensAfterPublish`, `TestInvitationsPanelOpensForPendingInvite`
  (Round 4) — the `<details>` sharing/invitations panels default closed and
  reopen exactly when they should (§4's `notes.go`).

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

**Browser E2EE conformance (Round 2, `testdata/e2ee/`, `make test-e2ee`).**
`conformance.mjs` runs the vendored `noplin-e2ee.js` under Node against real
ciphertext produced by the **official `joplin` CLI 3.6.2** and against
Joplin's own primitive test vectors — not just self-consistency. Wired into
`internal/web/e2ee_test.go`'s `TestE2EEConformanceNode` too, so `go test`
catches a regression here as well as the standalone `make test-e2ee` target.
No-ops without `node`. See §11.1.

**RSA/PPK share-key conformance (Round 3, `testdata/rsa/`, `make test-rsa`).**
`conformance.mjs` drives `vendor/rsa/noplin-rsa.js` plus the share-key
additions in `vendor/e2ee/noplin-e2ee.js` against **`node-rsa`** (the library
Joplin desktop/CLI use for PPK `RsaV1`) *and* **`@joplin/lib`**'s own crypto as
oracles, in both directions — proving a key Noplin's browser seals is one a
real client unseals, and vice versa. Wired into `internal/web/rsa_test.go`;
needs `node` + the integration `node_modules`. See §11.5.

**`jopItem` builder oracle (Round 3, `testdata/jopitem/`, `make test-jopitem`).**
`oracle.mjs` boots the real Joplin 3.6.2 client (`@joplin/lib`) against
in-memory SQLite and prints what `BaseItem.unserialize` returns for every
`testdata/serialized/` fixture (golden files checked in). `internal/serial`'s
`TestBuildJopItemOracleNode` consumes it and asserts `serial.BuildJopItem`
reproduces the same value **types and values** — the check that keeps
delta-with-items (§2.4) wire-safe. See §4's `jopitem.go`.

**Browser decrypted-export conformance (Round 3, `testdata/export/`,
`make test-export-js`).** `conformance.mjs` builds an in-memory account fixture
(including a method-9/FileV1 resource blob), packs a `.jex` with the same
`vendor/tar` core the browser uses (decrypting via `noplin-e2ee.js`), and
asserts the archive extracts with the **system `tar`** with byte-exact
decrypted contents and — the strongest check — **imports into the real
`joplin` CLI** when present. See §11.6.

**Client render-pipeline conformance (Round 4, `testdata/render/`, manual —
see §15.4).** `conformance.mjs` runs the real, vendored `render.js` under
Node in a `vm` context against the real vendored `marked.min.js`, asserting
on the HTML its `marked`+math-placeholder tokenizer/renderer pipeline
produces (fences, escaping, code-span interaction, the math placeholder
handoff). It deliberately stubs `sanitize()` as an identity pass-through
(no real DOM to walk), so the tag/attribute-scrub itself is instead covered
by `internal/web/render_test.go`'s `TestHostileMathIsInert` against the
policy-identical server-side sanitizer. Run by `make test-render` (a no-op
when node is absent), or directly with `node testdata/render/conformance.mjs`.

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
- `share_test.go` (Round 2) — `TestFolderShareTwoUsers`: two real users,
  read-write and read-only folder shares, acceptance, sync convergence in
  both directions, and — the key proof that read-only is **server-enforced**
  — a direct raw HTTP `PUT` from the read-only recipient (bypassing both the
  web UI and the CLI's own error handling) asserted to fail with **403
  `isReadOnly`**; plus unsharing and its propagation. `TestPublishNoteHTTP`:
  publishing via the API and fetching `GET /api/shares/{id}` unauthenticated.
- `deltaitems_test.go` (Round 3) — proves the delta-with-items sync
  optimization (§2.4) against the real CLI: with `feature.delta_with_items` on,
  a fresh sync makes **zero** per-item content GETs; with it off it falls back
  cleanly to per-item fetches; and an E2EE item rides through inline and still
  decrypts on the client either way.

### Testing layers at a glance

| Layer | Location | Proves |
|---|---|---|
| Unit | `internal/*/*_test.go` | Each component in isolation (store atomicity, config, sharing, 2FA, settings, backup, retention) |
| Serialization fixtures | `internal/serial` + `testdata/` | Byte-exact Joplin format compatibility |
| Protocol conformance | `internal/api/api_test.go` | Wire behavior, status codes, frozen error codes |
| Multi-backend conformance | `internal/store/storetest` + `sqldb/conformance_test.go` | Identical store behavior across SQLite/Postgres/MySQL, incl. `WriteTx` retry |
| E2EE crypto conformance | `testdata/e2ee/`, `make test-e2ee` | Browser crypto matches real Joplin CLI ciphertext |
| RSA/PPK conformance | `testdata/rsa/`, `make test-rsa` | Browser share-key sealing matches node-rsa / `@joplin/lib`, both directions |
| jopItem oracle | `testdata/jopitem/`, `make test-jopitem` | `BuildJopItem` matches the real client's `unserialize` (delta-with-items) |
| Export conformance | `testdata/export/`, `make test-export-js` | Browser-built `.jex` extracts with system tar and imports into the real joplin CLI |
| Math/MathML sanitization | `internal/mathext/*_test.go` | Hostile TreeBlood output never reaches the page; fail-closed fallback |
| SVG sanitization | `internal/svgclean/svgclean_test.go` | Uploaded SVG allowlist: rejects/strips scripts, styles, unsafe hrefs |
| Client render conformance | `testdata/render/conformance.mjs` (`make test-render`) | `render.js`'s marked+math pipeline matches the server pipeline's delimiter rules |
| Fuzz | `serial.FuzzParseProps` | Untrusted-input crash-freedom |
| Integration | `integration/` (real joplin CLI) | Real clients sync; web UI, JEX, sharing, and delta-with-items interop |

---

## 6. Extension points

Three of Round 1's four listed extension points shipped in Round 2, and the
three seams Round 2 left open (the `jopItem` delta optimization, client-side
E2EE key sealing for folder shares, and share-invitation email) **all shipped
in Round 3**. They're summarized here with a pointer to the section that
documents each, so the original seam description isn't lost.

**Additional database backends — shipped (§8).** The `store.Store`/`store.Q`
seam described here in Round 1 is exactly how PostgreSQL and MySQL/MariaDB
were added: not by writing new store packages per backend, but by adding a
`dialect.Dialect` layer underneath a *single* dialect-agnostic
`internal/store/sqldb` implementation. `store.go`'s package doc line still
says "The SQLite implementation lives in store/sqlite," which now reads as an
inaccurate historical artifact worth fixing — the implementation is
`internal/store/sqldb`, and it serves all three backends. See §8 for the
`Dialect` interface, per-dialect migrations, and the `WriteTx` retry
mechanism this added.

**Sharing/publishing — shipped (§9, §10).** `items.jop_share_id` now
routes real access control (§9.2), `GET/POST /api/shares` and
`/api/share_users` return live collections, and `isReadOnly` is emitted by
the ordinary item-write path when a read-only recipient attempts to modify a
shared item — proven server-side (not just UI-hidden) by an integration test
that issues a raw HTTP `PUT` bypassing the web UI and the Joplin CLI both.

**Browser-side E2EE — shipped (§11).** The web UI's *legacy* plaintext
editor still refuses encrypted notes (unchanged, permanent), but a parallel
`/notes/{id}/raw` path now lets the browser decrypt/re-encrypt E2EE notes
locally via WebCrypto, with the server remaining key-blind throughout.

**`jopItem` delta optimization — shipped (§2.4).** `DeltaItem.JopItem`
now inlines each changed item's content when `feature.delta_with_items` is on,
built by `serial.BuildJopItem` to match the client's own `unserialize` output
byte-for-byte, with a per-page key-presence contract and a byte-budgeted
prefix-truncation loop that preserves cursor semantics. A fresh CLI sync makes
zero per-item content GETs with it on and falls back cleanly with it off
(`integration/deltaitems_test.go`).

**Client-side E2EE key sealing for shared folders — shipped (§11.5).**
`share_users.master_key` is now populated end to end: the owner's browser
(`app-share-e2ee.js`) seals the folder's master key to the recipient's ppk
(clean-room `vendor/rsa/noplin-rsa.js`) at invite time, an owner "Send key"
button re-seals for recipients missing a key, and the recipient's browser
unseals it and re-encrypts it under their own master password on accept. The
two wire bugs that had blocked this — `public_key` returning the account id and
`POST /api/shares` dropping `master_key_id` — were fixed in the same round. The
server stays key-blind throughout.

**Share-invitation email — shipped (§12.6).** `email.SendShareInvite` is now
called from `handleShareInvite` (`internal/web/shares.go`) as a best-effort
async goroutine when SMTP is enabled, carrying the folder title and an accept
URL, and never failing the invitation.

---

## 8. Multi-database support: the dialect layer

Round 1 shipped with a single, SQLite-only store package. Round 2 replaces it
with **one** dialect-agnostic store implementation
(`internal/store/sqldb`) plus a small per-backend `Dialect` (`internal/store/
dialect`), so PostgreSQL and MySQL/MariaDB are additions at the SQL-rendering
layer, not parallel reimplementations of the service/API/web layers above
them — nothing outside `internal/db` and `internal/store` knows or cares
which backend is active.

### 8.1 Opening a backend

`db.Open(cfg)` (`internal/db/db.go`) dispatches on `cfg.DB.Driver`:

- **`sqlite`** (`OpenSQLite`) — unchanged from Round 1: two pools against one
  file (`Writer` capped at 1 connection with `_txlock=immediate`, `Reader`
  capped at 8), WAL mode, the file `chmod`ed `0600`.
- **`postgres`** (`openPostgres`) — `sql.Open("pgx", dsn)` (`jackc/pgx/v5`'s
  `stdlib` adapter), one pool sized by `cfg.DB.MaxConns`, `Writer == Reader`
  (Postgres is a true multi-writer server; there's no single-writer
  invariant to protect here — see §8.3 for how atomicity is instead
  guaranteed by transactions plus retry).
- **`mysql`** (`openMySQL`) — parses the DSN with
  `go-sql-driver/mysql.ParseDSN`, then **validates and, where safe, corrects**
  it before opening: `ParseTime=true` is a hard error (`db: mysql dsn must
  not set parseTime=true …` — Noplin scans every `*_time` column as `int64`
  unix-ms, never `time.Time`); an explicit collation other than
  `utf8mb4_bin` is a hard error (`db: mysql dsn collation must be
  utf8mb4_bin, got …`); an *unset* collation is defaulted to `utf8mb4_bin`
  for the caller. `Writer == Reader`, one pool sized by `MaxConns`, as with
  Postgres. The rationale (also in the `openMySQL` doc comment): a
  case-insensitive default MySQL collation would silently make equality
  comparisons on hex ids and content hashes case-insensitive, corrupting
  lookups keyed by exact id.

`DB.Close()` is dedup-aware: for Postgres/MySQL, where `Writer` and `Reader`
are the same `*sql.DB`, it closes once rather than double-closing.

### 8.2 Per-dialect migrations and schema differences

`internal/db/migrations/{sqlite,postgres,mysql}/` each hold the identical
four migrations — `0001_init.sql`, `0002_sharing.sql`, `0003_twofa.sql`,
`0004_platform.sql` — embedded together
(`//go:embed migrations/sqlite/*.sql migrations/postgres/*.sql
migrations/mysql/*.sql`) and selected by `Dialect.Name()` at migrate time.
The three trees are DDL ports of each other, not independent designs;
they differ only where the backends themselves force a difference:

| Concern | SQLite | PostgreSQL | MySQL/MariaDB |
|---|---|---|---|
| Boolean | `INTEGER` (0/1) | `BOOLEAN` | `TINYINT(1)` (0/1) |
| `*_time` | `INTEGER` | `BIGINT` | `BIGINT` |
| Blob | `BLOB` | `BYTEA` | `LONGBLOB` |
| Autoincrement PK | `INTEGER PRIMARY KEY AUTOINCREMENT` | `BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY` | `BIGINT ... AUTO_INCREMENT PRIMARY KEY` |
| Case-insensitive `email` | `COLLATE NOCASE` | `CITEXT` (extension) | `VARCHAR(255) COLLATE utf8mb4_general_ci` |
| Text ids | `TEXT` | `TEXT` | `CHAR(32)` (fixed-width, InnoDB key-length reasons) |

None of this is visible above the store layer — `model.User`/`model.Item`/etc.
are the same Go structs regardless of backend, and every `*_time` field is
always `int64` unix-ms in Go even though the underlying column type differs.

### 8.3 The `Dialect` interface, and `WriteTx` retry

```go
type Dialect interface {
    Name() string
    Rebind(query string) string
    Upsert(table string, insertCols, conflictCols, updateCols []string) string
    InsertIgnore(table string, cols, conflictCols []string) string
    EmptyBlob() string
    ForUpdate() string
    IsUniqueViolation(err error) bool
    IsRetryable(err error) bool
}
```

Every query in `internal/store/sqldb` is written **once**, in canonical form
with `?` placeholders. A `queries` struct (wrapping either `*sql.DB` or
`*sql.Tx`) memoizes `Dialect.Rebind` per canonical query string in a
`*sync.Map`: SQLite/MySQL's `Rebind` is the identity (both use `?` natively);
Postgres's rewrites each `?` to `$1, $2, …` left to right. `Upsert`/
`InsertIgnore` render `ON CONFLICT … DO UPDATE`/`DO NOTHING` for
SQLite/Postgres vs. `ON DUPLICATE KEY UPDATE`/`INSERT IGNORE` for MySQL (MySQL
infers the conflicting key from the row rather than taking an explicit
column list, so `conflictCols` is accepted but unused on that backend).
`EmptyBlob()` renders the zero-length-blob literal used by "meta" item reads
(`X''` / `''::bytea` / `_binary ''`). `IsUniqueViolation` and `IsRetryable`
classify driver errors: SQLite via `modernc.org/sqlite`'s
`SQLITE_CONSTRAINT_UNIQUE`/`SQLITE_BUSY`/`SQLITE_LOCKED`; Postgres via
SQLSTATE (`23505` unique, `40001`/`40P01` retryable — serialization
failure/deadlock); MySQL via error number (`1062` unique, `1213`/`1205`
retryable — lock deadlock/wait timeout).

**`WriteTx` retry** (`internal/store/sqldb/store.go`, `maxWriteRetries = 3`,
**no backoff/sleep between attempts**) wraps `BeginTx`/the caller's `fn`/
`Commit`: on any of the three failing with a `Dialect.IsRetryable` error (and
the context not yet cancelled), it rolls back and retries, up to 3 attempts
total. This exists because Postgres/MySQL, unlike SQLite's single-writer
pool, can genuinely fail a transaction with a transient serialization or
deadlock error under concurrent writers — something that structurally cannot
happen against the SQLite backend's single write connection. The retry
contract is proven directly:
`internal/store/sqldb/conformance_test.go`'s `testWriteTxRetries` injects a
transient error on the first two attempts (succeeds on the third — `WriteTx`
returns nil) and, separately, on every attempt (fails after exactly 3 — the
error is *not* retried indefinitely).

### 8.4 Why timestamps are always `int64`

Every `*_time` field in `internal/model` is `int64` unix-milliseconds, on
every backend, by deliberate choice (§8.1's MySQL `parseTime=false`
requirement exists specifically to preserve this). This keeps `internal/store/
sqldb`'s scan code identical across dialects — there's no
backend-conditional "is this a `time.Time` or an `int64`?" branch anywhere —
at the cost of losing each database's native timestamp indexing/timezone
features, which Noplin doesn't need (it never queries by wall-clock time
across timezones, only by cursor/counter ordering and TTL cutoffs computed
in Go).

### 8.5 Conformance testing

`internal/store/storetest` is a single, backend-agnostic test suite
(`RunConformance(t, newStore func(t) store.Store)`) exercising 13 areas —
user CRUD, session lifecycle, item CRUD/meta, change ordering + prune, lock
upsert/expiry, `WriteTx` rollback, sharing, 2FA columns, recovery codes,
password-reset tokens, settings, audit log, quota columns — identically
regardless of driver. `internal/store/sqldb/conformance_test.go` wires it up
three times: `TestSQLiteConformance` (always runs, temp-file DB),
`TestPostgresConformance`/`TestMySQLConformance` (skip with a
`make test-pg`/`make test-mysql` pointer unless `NOPLIN_TEST_POSTGRES_DSN`/
`NOPLIN_TEST_MYSQL_DSN` is set). The `Makefile` targets start a throwaway
`postgres:16`/`mariadb:11` Docker container on a random port, wait for
readiness, run the suite, and tear the container down — both no-op safely
when `docker` isn't installed, so plain `make test` never needs it.

---

## 9. The `user_items` fan-out model, access control, and the reconciler

Sharing needed an answer to "which items can this user see?" that stays a
single indexed lookup no matter how sharing is layered — nested folders,
multiple recipients, revocation, publishing. Round 2's answer is `user_items`:
a flat grant table, kept eventually-consistent by a background reconciler,
so every *read* path stays a plain join and all the complexity of *how*
someone got access lives in one place.

### 9.1 `user_items`: access-scoped reads

**A user "has" an item iff a `user_items` row (`user_id`, `item_id`) exists.**
Every item read in `internal/store/sqldb/items.go` — `ItemByName`,
`ItemMetaByName`, `ItemMetasByPrefix` (children/listing), `ItemByJopID` (web
note lookup) — joins through `user_items` on `(item_id, user_id)`. This means:

- A user's own items always have a `user_items` row (created alongside the
  item itself in `service.Items.Save`, §4's `internal/service` entry).
- A recipient of a folder share gains rows for every item in that folder —
  granted synchronously on invitation acceptance (§10.1) for existing items,
  and by the reconciler (§9.3) for items added afterward.
- Revoking access (unshare, leave, remove, or a folder's share simply being
  deleted) means deleting those rows — again handled both synchronously
  where possible and by the reconciler as a backstop.
- The sync delta feed doesn't need to separately consult `user_items` at
  read time: `changes` rows are fanned out to the same audience
  (`audienceForShare`, `internal/service/changes.go`) at write time, so a
  recipient's own `changes` rows already reflect what they can see, and
  `Delta.Changes`'s per-entry re-resolution (`ItemMetaByName`) is itself
  `user_items`-scoped, so a revoked/stale entry naturally resolves to
  nothing and is skipped.

### 9.2 `access.go`: write authorization

Read access is structural (proven by having reached the item via §9.1's
join); **write** access needs an explicit decision, made by the single
function `internal/service/access.go` exports:

```go
func canWriteItem(ctx context.Context, q store.Q, requesterID string, it *model.Item) (bool, error)
```

1. `it.UserID == requesterID` → the owner can always write.
2. `it.JopShareID == ""` and not the owner → **not writable.** A visible item
   with no share id and a non-owning requester is an anomaly (should be
   structurally impossible given §9.1) — fail closed rather than assume
   writable.
3. Otherwise, load the share by `it.JopShareID`; a gone share → not writable.
4. The share's owner can always write.
5. Otherwise, look up the requester's `share_users` row for that share:
   writable iff `Status == ShareAccepted && CanWrite`.

`service.Items.Put`/`Delete` call this and return `service.ErrReadOnlyItem`
on `false`, which `internal/api/items.go`'s `mapServiceErr` turns into
**403 `isReadOnly`** — enforced at the ordinary sync-protocol item write
path, so a real Joplin desktop/mobile/CLI client hitting a read-only shared
folder is rejected exactly the same way the web UI is (proven by an
integration test that bypasses both the web UI and the Joplin CLI's own
error handling and issues a raw HTTP `PUT`). Note-publish shares (type 1)
never reach the share-membership branches here at all: `PublishNote` sets no
`jop_share_id` and creates no `user_items` rows, so a published note's
write access is unaffected by publishing — only the owner (and, if it also
happens to live in a shared folder, that folder's recipients) can ever write
it.

### 9.3 The reconciler (`sharesync.go`)

`service.NewShareSync(st, log, interval)` builds `ShareSync`, a
change-log-driven background job that keeps `user_items` (and the
`changes` fan-out) converged with `shares`/`share_users` membership.
`interval <= 0` defaults to 5 seconds (`cmd/noplin/serve.go` passes `0`); a
buffered (cap-1) **nudge channel** (`Nudge()`) lets `service.Items.Save`/
`Delete` wake the reconciler immediately after a shared-item write, so in
practice items usually propagate to recipients well under the 5s tick.

**Algorithm** (`RunOnce`, batches of 100 change rows via
`ChangesAfterGlobal`, a `user_id`-unfiltered variant of the delta query):

1. Read the persisted cursor (`key_values["share_sync.cursor"]`).
2. Fetch the next batch of change rows after the cursor.
3. Collapse the batch to distinct item ids (first-seen order; since the batch
   is counter-ordered ascending, a later row's `(itemName,
   previousShareID)` wins for a given item).
4. For each distinct item, `reconcileItem`:
   - If the item is gone (deleted), delete any lingering `user_items` rows
     for it (a safety net — `Items.Delete` normally already did this) and
     record delete changes.
   - Otherwise compute the **desired audience**: owner + share owner +
     accepted recipients if the item carries a live folder share, else just
     the owner.
   - Diff against the **current** audience (`UserIDsByItem`): `CreateUserItem`
     (an `InsertIgnore`) newly-desired users, `DeleteUserItem` users no
     longer desired — each recorded as a `changes` row **only when the
     underlying mutation actually happened** (insert/delete reported a real
     change, not a no-op).
5. Only after the whole batch is reconciled, persist the cursor as the
   batch's max counter, in its own `WriteTx`.
6. Loop until a batch comes back short (< 100 rows) — caught up.

Every `shareSyncRepairEvery` (120) scheduled cycles, `Schedule` also runs
`checkForMissingUserItems`: for every live folder share, for every item
carrying that share id, `CreateUserItem` (idempotent) any row that's
missing. This is the backstop for a grant that got lost mid-flight (e.g. a
crash between chunks of a large `grantShareItems` call on invitation accept).

**Idempotency argument.** Every mutation the reconciler performs is a no-op
when the desired state already holds: `CreateUserItem` is `InsertIgnore` on
the `(user_id, item_id)` unique constraint (a duplicate grant silently does
nothing), `DeleteUserItem` reports whether a row was actually deleted (a
duplicate revoke silently does nothing), and a `changes` row is only ever
appended when the underlying `user_items` mutation actually happened — so
replaying an already-applied batch produces **zero** new rows and **zero**
new changes. Combined with persisting the cursor *after* the batch's work
completes (not before), a crash mid-batch simply replays that batch on
restart with no observable difference. This is proven directly by
`TestReconcilerCrashReplayIdempotent` (reset the cursor to 0 after
convergence, replay `RunOnce`, assert an identical `user_items` snapshot and
zero new changes) and by a `runToFixedPoint` test helper used throughout
`sharesync_test.go` (runs `RunOnce` repeatedly — up to 20 times — and asserts
the change count stops growing, i.e. the reconciler's own emitted changes
don't cause it to loop forever reconciling itself).

---

## 10. Sharing & publishing: services and endpoints

### 10.1 `service.Shares`

`Shares{st store.Store, now func() int64}`, built via `NewShares(st)`.
Exported surface:

```go
CreateFolderShare(ctx, owner, folderJopID, masterKeyID string) (*model.Share, error)
PublishNote(ctx, owner, noteJopID, password string, expiresTime int64, allowAnonymousEdit, storePlaintext bool) (*model.Share, error)
DeleteShare(ctx, owner, shareID) error
AddRecipient(ctx, owner, shareID, email string, canWrite bool, masterKey string) (*model.ShareUser, error)
Respond(ctx, user, shareUserID string, accept bool) error
Leave(ctx, user, shareUserID string) error
RemoveShareUser(ctx, requester, shareUserID string) error
SetRecipientMasterKey(ctx, owner, shareUserID, masterKey string) error
SetRecipientCanWrite(ctx, owner, shareUserID string, canWrite bool) error       // change a recipient's read/write access
SetAllowRecipientPublish(ctx, owner, shareID string, allow bool) error          // folder-share opt-in for recipient publishing
SetSuspended(ctx, owner, shareID string, suspended bool) error                  // owner-only pause/resume; note + publish shares only (§18.7)
SharesFor(ctx, owner) ([]model.Share, error)                                    // owned shares, type-100 filtered out (sync wire)
Recipients(ctx, owner, shareID) ([]ShareUserView, error)                        // type-agnostic (web UI)
FolderRecipients(ctx, owner, shareID) ([]ShareUserView, error)                  // folder-only (sync wire)
IncomingInvitations(ctx, user) ([]InvitationView, error)
ShareInfoByJopID(ctx, owner, jopID) (*ShareInfo, error)
MayPublish(ctx, user, jopID string) (bool, error)                               // publish-form visibility
ServableNote(ctx, share) (*model.Item, error)                                   // publish serve resolver (binds to ItemID)
PublicNoteShare(ctx, shareID) (*model.Share, error)
PublicKeyForEmail(ctx, email) (RecipientPpk, error)
SetInviteNotifier(fn func(shareID, recipientEmail, inviterEmail string))        // best-effort invite email (web + sync API)
// Web-only single-note sharing (model.ShareNoteUser == 100; never on the sync wire):
ShareNoteWithUser(ctx, owner, noteJopID, email string, canWrite bool) (*model.ShareUser, error)
NoteShareForViewer(ctx, viewerID, noteJopID string) (*model.Share, *model.ShareUser, error)
NoteUserShare(ctx, owner, noteJopID) (*model.Share, []ShareUserView, error)
```

Notable behavior: `CreateFolderShare` only accepts a **root** folder
(`JopParentID == ""`) and is idempotent (resharing returns the existing
share); Round 3 added the `masterKeyID` parameter — a re-share with a non-empty
value that differs updates the stored id, but an empty value never clobbers a
previously stored one (§3.9). `SetRecipientMasterKey` (Round 3, owner-only)
stores a browser-sealed folder key onto an existing recipient membership,
backing the "Send key" re-seal (§11.5); `PublicKeyForEmail` now returns a
`RecipientPpk` carrying the recipient's *ppk* id (not the account id) so a
sealed key the client can actually unseal is produced. `PublishNote` only
accepts notes, bcrypt-hashes a non-empty password
(cost 12, same as the account password hash), and is idempotent per note
(republishing updates password/expiry on the existing row rather than
creating a second one). `DeleteShare` on a folder share walks every accepted
recipient and revokes their `user_items` access (recording deletes) before
removing the `share_users`/`shares` rows; on a publish link it just deletes
the row. `AddRecipient` rejects self-invites and duplicate invites.
`Respond(accept=true)` synchronously grants `user_items` access to every
item currently in the folder, in chunks of 100 (`shareGrantChunk`, one
`WriteTx` per chunk) — so an accepting recipient doesn't have to wait for the
reconciler's next pass to see existing content; only *future* additions to
the folder rely on the reconciler (§9.3). `Leave`/`RemoveShareUser` both
revoke access the same way; `RemoveShareUser` authorizes either the invitee
(self-removal) or the share owner (kicking a recipient). `PublicNoteShare`
never distinguishes "folder share" from "doesn't exist" (nor "suspended" from
"doesn't exist") in its response, so an unauthenticated caller can't use it to
probe for a folder share's existence or tell a paused link from an absent one.
It is the single chokepoint for every anonymous type-1 entry point (public
page, unlock, resource, anonymous edit, and the no-session API GET), so its
suspend gate covers all of them at once (§18.7).

### 10.2 The public publish page

`internal/web/public.go` serves `GET /shares/{id}`, `POST
/shares/{id}/unlock`, and `GET /shares/{id}/resource/{resourceID}` —
deliberately **outside** the `authed()` wrapper; the share row itself is the
sole authorization, no session is consulted. Per-request, in order: unknown
id, a folder share (not a note publish), or a suspended (paused) link
(§18.7) → not-found; expired
(`ExpiresTime > 0 && now > ExpiresTime`) → expired page; password set and no
valid unlock cookie → password form; item gone or currently
`JopEncryptionApplied` → the appropriate graceful notice (§11.4 covers the
encrypted case); otherwise render. **Nothing is cached or snapshotted** —
every request re-derives all of this from the live item and share rows, so
there is no "stale" state to reason about; a note that changes encryption
status, gets unpublished, or expires is reflected on the very next view.

The unlock cookie (`POST /shares/{id}/unlock`, bcrypt-compared against
`PasswordHash`) is `HMAC-SHA256(shareID ‖ 0x00 ‖ PasswordHash)`, keyed by a
random-per-process `unlockKey` (`web.Handler`) — deriving the cookie from the
*current* password hash means a republish with a new password (or a
different hash entirely) invalidates every previously issued unlock cookie
without needing an explicit revocation list. The public page and its
resource route use a separate, deliberately tighter
`publicCSP = "default-src 'none'; img-src 'self' data:; style-src
'unsafe-inline'; form-action 'self'; base-uri 'none'; frame-ancestors
'none'"` — no scripts at all, and (unlike the authenticated UI's CSP) no
`style-src 'self'`, because the template inlines all of its own CSS and has
no `/static` dependency. **This is why math (§15) had to be a server-side,
markup-only feature to work here at all:** with no `script-src` present at
all, a client-side MathML/highlighting library was never an option for this
page. `internal/mathext` renders `$...$`/`$$...$$`/`\begin{env}` to sanitized
MathML and `goldmark-highlighting`+chroma render fenced code to classed
`<span>`s — both plain HTML the browser displays with zero script, so
`publicCSP` needed **no changes** to support either; the chroma stylesheet is
simply inlined into this template's own `<style>` block (§4's `chroma.go`)
rather than fetched, keeping the "no `/static` dependency" property intact.

---

## 11. Browser-side E2EE

Round 1's E2EE story was pure server-side passthrough: the server stored and
forwarded ciphertext, and the web UI simply refused to render or edit
encrypted notes (§2.6). Round 2 adds a **second**, parallel path
(`internal/web/e2ee.go` + browser JS) that lets the web UI decrypt and
re-encrypt E2EE notes **in the browser**, without touching that invariant —
the Go server still never sees a key or a plaintext byte.

### 11.1 The crypto engine

`internal/web/static/vendor/e2ee/noplin-e2ee.js` is a small, independently
written JS module (`window.NoplinE2EE` in-browser, also `module.exports`
under Node for testing) — its header comment is explicit that it is a
**clean-room reimplementation** of the relevant slice of Joplin's own
`EncryptionService` (decrypt + re-encrypt only), not a copy of Joplin's
source, verified against real ciphertext (§11's testing note below).

- **Content encryption:** AES-256-GCM via WebCrypto (`crypto.subtle`), 12-byte
  random IV, 16-byte GCM auth tag, 32-byte random salt per encrypted block.
- **Key derivation:** PBKDF2-SHA512, with the iteration count depending on
  Joplin's own per-method scheme (mirrored exactly so real Joplin-produced
  ciphertext decrypts correctly): method 8 (`KeyV1`, master keys) —
  220,000 iterations; method 9 (`FileV1`, resources) and method 10
  (`StringV1`, notes — the default for new items) — 3 iterations each.
  Methods 1-7 are legacy SJCL-based (AES-CCM/OCB2) and are **decrypt-only**,
  delegated to the vendored `sjcl.js`.
- **`requireSubtle()`** guards every crypto primitive: if `crypto.subtle` is
  unavailable (non-secure context — see §11.4), every call throws
  immediately with an explicit "requires a secure context" error rather than
  failing silently or falling back to something weaker.

**Verified against real ciphertext, not just self-consistency:**
`testdata/e2ee/joplin_cli_vectors.json` contains actual encrypted items
produced by the **official `joplin` CLI 3.6.2**, and
`testdata/e2ee/joplin_primitive_vectors.json` contains block-level vectors
copied from Joplin's own test utilities. `testdata/e2ee/conformance.mjs`
(run under Node) decrypts both against `noplin-e2ee.js`, asserts a master
key unwraps to the expected 512-hex-char string, a folder/note item decrypts
to the expected title/body, a wrong password is rejected, and a full
encrypt→decrypt round trip reproduces the original plaintext. Wired into
`make test-e2ee` (no-ops without `node`) and into
`internal/web/e2ee_test.go`'s `TestE2EEConformanceNode` (shells out to the
same script, fails unless it reports "ALL PASSED").

### 11.2 The JED envelope

"JED" (from Joplin's own header-encoding function names;  the code doesn't
spell out an expansion) is a **text envelope produced and consumed entirely
client-side** — the Go server treats it as an opaque string:

```
"JED01"                 5-char identifier: "JED" + 2-hex header-template version
6-hex metadata length    length (hex) of the metadata block that follows
  2-hex encryptionMethod e.g. "0a" = 10 (StringV1)
  32-char masterKeyId    hex item id of the master key used
then, repeated per block:
  6-hex block length     length (hex) of the JSON that follows
  {"salt","iv","ct"}     one AES-GCM (or legacy SJCL) encrypted chunk, base64 fields
```

StringV1 (note) content is chunked at 65,536 UTF-16 code units per block,
mirroring Joplin's own chunking. The **only** JED-aware Go code anywhere is a
cheap prefix sniff in `internal/web/e2ee.go`:
`jedIdentifierRe = regexp.MustCompile(`^JED\d\d`)` — used purely so
`handleNoteSaveEncrypted` can reject an obviously-non-JED submission (e.g.
accidental plaintext) without parsing or understanding the format at all.

### 11.3 `/notes/{id}/raw` and key-blindness

```go
GET  /notes/{jopID}/raw   → handleNoteRaw
POST /notes/{jopID}/raw   → handleNoteSaveEncrypted
```

`handleNoteRaw` returns the note's stored `encryption_cipher_text` verbatim,
plus the account's `masterKeys[]` array and `activeMasterKeyId` read from its
**existing `info.json` sync-metadata item** — Round 2 added no new
master-key endpoint; it just serves the same blob a real Joplin client
already downloads on every sync. Each master key's `Content` field is itself
still encrypted under the account's E2EE master password, so the server
never possesses anything it could use to decrypt. `handleNoteSaveEncrypted`
requires the note to already be `JopEncryptionApplied`, requires the
submitted `cipher_text` to pass the JED prefix sniff (§11.2), and otherwise
just calls the ordinary `items.Save` path — the server treats the new
ciphertext exactly like any other item content update, including quota
charging and change-log fan-out (§9). The package doc in `e2ee.go` states the
guarantee plainly: the server is deliberately **key-blind** — these handlers
move only ciphertext and already-encrypted key material; the master
password, derived keys, and plaintext never reach the Go process.

### 11.4 Secure-context requirement and the publish interaction

There is **no server-side enforcement** of HTTPS for E2EE specifically (no
`isSecureContext` check in Go, no redirect) — it's enforced by the browser
platform itself: WebCrypto's `crypto.subtle` is simply `undefined` outside a
[secure context](https://developer.mozilla.org/en-US/docs/Web/Security/Secure_Contexts)
(HTTPS or `localhost`). `app-e2ee.js` checks for this on load and disables
the password field with an explanatory message if absent; `noplin-e2ee.js`'s
`requireSubtle()` is a second, defense-in-depth guard at the crypto-primitive
level (§11.1). See README's [Browser E2EE](README.md#browser-e2ee) for the
operator-facing framing of this requirement.

**Publishing and E2EE:** `Shares.PublishNote` and `handleNotePublish` have no
encryption check at all — publishing an encrypted note is technically
allowed. The web UI hides the publish form for an encrypted note as a UI
nicety (`Data.Encrypted` in `note.html`), but the real guard is on the read
side (§10.2): `handlePublicShare` re-checks `JopEncryptionApplied` **fresh,
every request**, so there's no snapshot to go stale — an encrypted note's
public link always shows the graceful "cannot be displayed" notice, for as
long as it stays encrypted, full stop. `TestEncryptedPublishGraceful` pins
this: publish succeeds server-side, the public page never leaks ciphertext
or errors, it just declines to render.

### 11.5 Browser-side E2EE key sealing for folder shares (Round 3)

Sharing an **encrypted** notebook requires wrapping the folder's E2EE master
key to each recipient so their clients can read it — and doing so without the
server ever seeing the plaintext key. Round 3 implements this end to end in the
browser (`internal/web/static/app-share-e2ee.js`), on top of two clean-room JS
primitives and three key-blind endpoints (`internal/web/e2ee_keys.go`, §4):

- **RSA/PPK crypto** — `vendor/rsa/noplin-rsa.js` is an independently written
  implementation of Joplin's PPK `RsaV1` format (PKCS#1/SPKI/PKCS#8 PEM import,
  BigInt RSAES-PKCS1-v1_5, node-rsa-compatible multi-block). Its header
  documents the deliberate trade-off that it is **not** constant-time: this
  runs only in the folder owner's / recipient's own browser against their own
  keys, with no remote decryption oracle, so the timing channel a server-side
  RSA would expose doesn't exist here. `noplin-e2ee.js` gained
  `encryptMasterKeyContent` (method 8 / KeyV1, to re-encrypt an unsealed key
  under a master password) and `decryptResourceBlob` (method 9 / FileV1 +
  legacy).
- **Endpoints (all key-blind):** `GET /e2ee/keys` (the caller's own ppk +
  master keys, verbatim from `info.json`), `GET /e2ee/recipient_key?email=`
  (a recipient's ppk), and `POST /e2ee/master_keys` (upserts one
  ciphertext-shaped entry into the caller's *own* `info.json` through
  `items.Save` so it syncs; never creates `info.json`). The owner re-seal is
  `POST /share_users/{id}/master_key` (audit `share.reseal`).

**The three flows** (`app-share-e2ee.js`), all keeping the server key-blind:

1. **Invite (owner).** The owner's browser fetches the folder's own master key
   (`GET /e2ee/keys`), decrypts it with the owner's master password, fetches
   the recipient's ppk (`GET /e2ee/recipient_key`), RSA-seals the key to it,
   and submits the sealed blob with the invite. It blocks with a clear error if
   the recipient has no ppk or a non-`RsaV1` key. The server backstops this:
   an invite to an encrypted share (`share.MasterKeyID != ""`) that arrives
   with no sealed key is **refused** (`handleShareInvite`), so a recipient can
   never end up able to sync the folder but not read it.
2. **Re-seal / "Send key" (owner).** For a recipient whose membership has an
   empty sealed key (e.g. an invite created before sealing existed), the owner
   sees a **Send key** button that runs the same sealing and stores the result
   via `SetRecipientMasterKey`.
3. **Accept (recipient).** On accept, the recipient's browser decrypts their
   own ppk private key with their master password, unseals the received folder
   key, **re-encrypts it under their own master password** (method 8 / KeyV1)
   and installs it into their `info.json` (`POST /e2ee/master_keys`) **before**
   the accept is submitted — so every one of their synced devices, and the web
   note viewer, can immediately read the shared notes.

**Wire fixes this depended on.** Two Round-2 bugs would have made real clients
unable to unseal: `GET /api/users/{email}/public_key` returned the *account*
id rather than the ppk's own id (the client stamps that id into the sealed
JSON as `ppkId` and rejects a mismatch on unseal), and `POST /api/shares`
silently dropped `master_key_id`. Both are fixed (§2 endpoint table, the
`internal/api/shares.go` and `service.Shares` per-file entries). The crypto is
proven by `testdata/rsa/conformance.mjs` (`make test-rsa`) against **node-rsa
and `@joplin/lib`** as oracles, in both directions (§5).

**Known limitation:** the web UI can *use* an existing ppk but cannot
*generate* one — a user who has never enabled E2EE in a Joplin client has no
keypair to seal to or unseal with, and must run a Joplin client once first
(§6).

### 11.6 Web JEX export: scoped, server-streamed and browser-decrypted (Round 3)

The web export (`internal/web/export.go`, gated by `feature.web_jex_export`)
lets a user export their own notes to a `.jex` archive, choosing a **scope**
resolved by the `internal/jex` scope helpers (§4's `scope.go`): `mine`
(`OwnedMetas`), `shared` (`SharedMetas`), or a single `notebook`
(`SubtreeMetas` — the folder's whole subtree plus referenced resources and
tags, walked over `jop_parent_id` via `ItemMetasByJopParent`, which the
Round-3 `0005` index backs). `GET /export` shows a scope picker with pre-flight
item/encrypted counts; a per-user one-at-a-time guard
(`acquireExport`/`releaseExport`) bounces a second concurrent export; every run
records a `jex.export` audit row. Two export paths share the scope resolution:

- **Server-streamed** (`POST /export.jex`) calls `jex.ExportItems(…,
  skipEncrypted=true)` and streams the tar straight to the response. Because
  the server is key-blind, any E2EE item is **skipped and counted**
  (`ExportStats.EncryptedSkipped`) rather than written as undecryptable
  ciphertext.
- **Browser-decrypted** (E2EE accounts) keeps the server key-blind while still
  producing a fully readable archive: `GET /export/manifest` returns the item
  list plus the account's still-encrypted master keys; the browser fetches each
  item's bytes from `GET /export/item` (a strict name allowlist —
  `<32hex>.md`, `.resource/<id>`, or `info.json`), decrypts everything with the
  master password using `noplin-e2ee.js`, and assembles a real USTAR `.jex`
  entirely in JS. The stack is clean-room: `vendor/tar/noplin-tar.js` (a USTAR
  *writer*), `vendor/tar/noplin-export-core.js` (the DOM-free assembler) and
  `app-export-e2ee.js` (the page controller), which downloads the finished
  archive as a `Blob`. A per-item decrypt failure becomes a warning, not a
  whole-export failure.

  **Memory note:** the browser path builds the **entire archive in RAM** before
  the download begins, so a very large encrypted account is bounded by browser
  memory; the CLI `noplin export` streams to disk without that ceiling (but
  can't decrypt E2EE items).

This is proven by `testdata/export/conformance.mjs` (`make test-export-js`):
it packs a JEX with the same core the browser uses and asserts the archive
extracts with the **system `tar`** with byte-exact decrypted contents, and —
the strongest check — **imports into the real `joplin` CLI** when it's present
(§5).

---

## 12. Two-factor authentication, email, and password reset

### 12.1 `internal/twofa`: secrets, encryption at rest, recovery codes

`twofa.ResolveKey(configSecret, dataDir) ([]byte, error)` produces the
32-byte AES-256 key used both here and by the setup wizard's bootstrap file
(§13.2): a non-empty `secret_key` config value is SHA-256-stretched into a
deterministic key (stable across restarts given the same config); an empty
value falls back to `<dataDir>/secret.key` — read if present, else 32 random
bytes generated and persisted there (`0600`, dir `0700`). `twofa.NewManager(key)`
wraps that key: `Generate(issuer, account)` creates a fresh TOTP secret plus
a 256×256 QR PNG and an `otpauth://` URI; `Verify(encSecret, code)` decrypts
and validates. TOTP parameters are the standard interoperable defaults:
HMAC-SHA1, 6 digits, 30-second period, 20-byte secret, ±1 step skew
tolerance — chosen so any mainstream authenticator app (Google
Authenticator, Aegis, Bitwarden, 1Password, …) works unmodified.

**Encryption at rest:** AES-256-GCM (`Encrypt`/`Decrypt` on `Manager`) — a
random nonce per encryption, `base64(nonce ‖ ciphertext)` stored in
`users.totp_secret`; the raw secret is never persisted. **Recovery codes:**
`GenerateRecoveryCodes(10)` produces 10 codes, each 5 random bytes hex-encoded
as `xxxxx-xxxxx` (~40 bits of entropy), stored **bcrypt-hashed** (cost 10 —
lower than the password cost of 12, since these are high-entropy random
values, not user-chosen secrets) and shown to the user in plaintext exactly
once, at enrollment.

### 12.2 `service.TwoFA`

`NewTwoFA(st, mgr, issuer)` (issuer defaults to `"Noplin"`). `Setup` generates
and persists a pending (unconfirmed) secret; `PendingEnrollment` rebuilds the
QR for an in-progress setup; `Enable(user, code)` verifies the code against
the pending secret and, on success, flips `TOTPEnabled`, generates+stores 10
fresh recovery codes (replacing any prior set), and returns them once (wrong
code → `(nil, nil)`, not an error). `Disable` clears the secret, enabled
flag, and recovery codes. `AdminReset` does the same **plus clears
`TOTPRequired`** — so a reset user isn't immediately re-locked into the
enrollment gate before they've had a chance to re-enroll. `SetRequired`
toggles `TOTPRequired` alone. `VerifyLogin(user, code)` tries the live TOTP
code first, then falls through to unused recovery codes
(case/dash-insensitive comparison), consuming one on match.

### 12.3 The pending-2FA login gate

A 2FA-enrolled user's `POST /login` does **not** issue a session. On a
correct password, `handleLogin` (`internal/web/auth.go`) calls
`setPending2FA`, which sets a signed, short-lived (5 minute) cookie —
`base64(userID‖"|"‖expiry) ‖ "." ‖ HMAC-SHA256(...)`, keyed by a random
per-process `twoFAKey` — and redirects to `GET /login/2fa`. Only
`POST /login/2fa` (`internal/web/twofa_login.go`), after validating that
cookie and a correct TOTP/recovery code via `TwoFA.VerifyLogin`, calls
`auth.CreateSession` and sets the real session cookie. An admin-required,
not-yet-enrolled user (`TOTPRequired && !TOTPEnabled`) is separately confined
by `Handler.authed` to `/account` (and its 2FA-setup sub-routes) plus
`/logout` — `enrollmentExempt(path)` is the exact allowlist — on every
authed request until enrollment completes.

### 12.4 Why the sync API stays 2FA-free

`internal/api` has **zero** references to 2FA/TOTP anywhere in its source —
this isn't an oversight, it's the design: 2FA is enforced exclusively at the
web UI's login flow (§12.3). A Joplin desktop/mobile/CLI client always
authenticates with just email+password via `POST /api/sessions`, unchanged
from Round 1, because the fixed Joplin sync protocol has no second-factor
step and Noplin can't invent one without breaking compatibility with real
Joplin clients. 2FA protects the higher-value target (a long-lived, phishable
browser session); sync sessions remain bcrypt-password-gated and bounded by
`session_ttl_hours` as before.

### 12.5 Admin oversight

`handleAdminUser2FAReset`/`handleAdminUser2FARequire`
(`internal/web/admin.go`) call `TwoFA.AdminReset`/`SetRequired` directly and
record `audit.TwoFAReset`/`audit.TwoFARequire` (§13.5).

### 12.6 `internal/email`

`Config{Enabled, Host, Port, Username, Password, From, TLSMode}` (no separate
display-name field — embed one in `From`, e.g. `"Noplin <noplin@x.com>"`).
`NewSender(cfg)` returns a `Sender` using stdlib `net/smtp` + `crypto/tls`
(no third-party SMTP library) with a 15s timeout. `TLSMode` selects the
connection strategy at `dial` time: `"tls"` — implicit/full TLS from connect
(port 465-style); `"starttls"` (default) — plain connect, then `STARTTLS`
upgrade if the server advertises it, else continues in cleartext; `"none"` —
cleartext throughout (trusted local relay only). A disabled sender's `Send`
returns `ErrDisabled` immediately. `SendPasswordReset` is called from the
password-reset flow (§12.7); `SendShareInvite` is called from the folder-share
invite handler (Round 3 — `internal/web/shares.go`'s `sendShareInviteEmail`,
fired as a best-effort async goroutine when SMTP is enabled, carrying the
folder title and an accept URL and never failing the invite; §11.5). **Round
4:** both functions gained an `appName` parameter (the caller resolves it via
`h.appName()`, §17.4) substituted into the subject line and body in place of
the previously hardcoded "Noplin", so a branded deployment's outbound email
matches its configured name. **July 2026:** four more senders were added, all
plaintext with a fixed subject and any user-controlled value (note title,
sender) confined to the body (so no header-injection surface): `SendUserInvite`
and `SendUserInviteNoPassword` (new-account invites — the former carries a
temporary password, the latter never does; §18.4), `SendNoteShareNotice`
(single-note share notification; §18.1), and `SendPublishLink` (email a
published note's public link to a recipient, optionally including the
password; §18.5). `SendShareInvite` is now dispatched through a service-level
notifier (`Shares.SetInviteNotifier`) so it fires from both the web and
sync-API invite paths (§10).

### 12.7 Password reset flow

`internal/web/passwordreset.go`: `issueResetToken` generates 32 random bytes
hex-encoded as the raw token, stores `SHA-256(token)` (a fast hash is
appropriate here — the *token* carries the entropy, not a user secret) with
a 1-hour expiry, after first deleting every prior token for that user (so at
most one is ever live). `handleForgot` always renders the same response
regardless of whether the email matched a real account (no existence
oracle) and is gated behind `!featureEnabled("smtp")` → an "unconfigured"
state, never a silent failure. Redeeming a token
(`handleReset`) checks `!used && !expired`, marks it used, and — in the same
`WriteTx` — updates the password hash **and calls
`DeleteSessionsByUser`**, revoking every existing session (web and API) on
the account, so a password reset can't leave a stolen session alive.

---

## 13. Admin platform: settings, setup, quotas, metrics, audit, trusted-proxy IP

### 13.1 `internal/settings`: DB-backed runtime settings

`Service{st, ttl: 5*time.Second, cache map[string]string, ...}` — a
short-TTL, in-memory-cached read-through over the `settings` table (§3.11).
`Bool(key, def)`/`Int(key, def)`/`String(key, def)` return the cached DB
value if present and parseable, else `def` — **the DB value always wins over
the config default when present**; absence of a row means "use `def`". Reads
hit a 5-second cache (`snapshot()`), refreshed on demand by any write from
the *same* process (`Set*` calls `reload()` immediately after writing) and
otherwise passively once the TTL lapses — so a setting change is visible
process-wide within a few seconds even across multiple `noplin serve`
instances sharing one external database. A transient store error during
`reload` preserves the last-known cache rather than reverting to defaults
("a transient DB blip never flips a feature" — package comment). The
nine `config.toml`-backed feature-flag/quota keys, no others among these:
`feature.smtp`, `feature.twofa`, `feature.publishing`,
`feature.folder_sharing`, `feature.web_jex_import`, `feature.web_jex_export`
(Round 3), `feature.delta_with_items` (Round 3 — the delta-with-items kill
switch, §2.4), `feature.metrics`,
`quota.default_max_total_size`. `internal/web/admin_platform.go`'s
`handleAdminSettings`/`handleAdminSettingSet` are the only writers, and
record `audit.SettingsChange`/`audit.QuotaChange`; these nine are exactly
what the admin Settings page's effective-value/source table shows.
**Round 4** adds three more keys through the same `Service` (String-typed,
no config.toml default to fall back to — `""` is a valid "unset" value for
all three): `branding.app_name` (the display-name override, §17.4) and
`branding.logo_version`/`branding.favicon_version` (cache-busting counters
bumped on every upload/reset, §17.2). These are written by `branding.go`'s
handlers, not `admin_platform.go`, and — being asset metadata rather than a
`config.toml`-backed toggle — deliberately don't appear in the Settings
page's feature-flag table.
The runtime backup schedule follows the same outside-the-allowlist pattern:
`backup.enabled`, `backup.interval_value`, `backup.interval_unit` and
`backup.anchor_time` are written only by `admin.go`'s
`handleAdminBackupSchedule`, which validates the tuple as a unit through
`backup.ScheduleFromValues` — they must never join the generic settings
allowlist. `backup.last_run_ms`/`backup.last_status` are display-only:
written by the backup runner after every attempt (scheduled or manual),
never scheduling input, never writable from any HTTP surface.

### 13.2 `internal/setup`: the first-run wizard and bootstrap encryption

`setup.Required(cfg, bootstrapExists)` is false if a bootstrap file already
exists; true if `cfg.Setup.RequireWizard`; otherwise true only when the
driver is non-sqlite *and* `cfg.DB.DSN == ""` (a configured sqlite driver, or
a non-sqlite driver with a DSN already filled in, never triggers it).
`NewWizard(cfg, key, log).Handler()` is a **standalone** `http.ServeMux`
(`GET /setup` form, `POST /setup/test` — opens+pings without persisting,
`POST /setup/create` — opens, runs `d.Migrate`, then saves) served alone,
with no app/API mounted alongside it, on `cfg.Listen` until it completes
(`cmd/noplin/serve.go`'s `resolveBoot`) or the process is signaled.
`wz.Done()`/`wz.Result()` (closed via `sync.Once` after a successful save)
hand the chosen config back to `resolveBoot`, which re-applies it and
proceeds to the real boot. The wizard does **not** create an admin user —
that remains a separate `noplin user add --admin` step.

**Bootstrap encryption:** `Bootstrap{Driver, DSN, MaxConns}` is
JSON-marshaled, then AES-256-GCM-encrypted (nonce prepended to ciphertext)
with the **same** `twofa.ResolveKey`-derived key as §12.1, and written to
`cfg.BootstrapPath()` = `<data_dir>/bootstrap.json.enc` (`0600`, dir
`0700`). Every subsequent boot (and every `--config`-taking CLI subcommand,
via `cmd/noplin/db.go`'s `resolveDBConfig`) loads and decrypts this file
first and, if present, applies it over the `[db]` values from `config.toml`
— so `config.toml`'s `[db]` section is only the *pre-wizard fallback* once a
bootstrap file exists.

### 13.3 Per-user quotas

`users.total_size` (§3.1) is a **maintained running counter**, not computed
on demand: `internal/service/items.go`'s `chargeQuota` runs inside the same
`WriteTx` as every create/update, calling
`q.AddUserTotalSize(ctx, ownerID, delta)` (`UPDATE users SET total_size =
total_size + ? WHERE id = ?`) with the item's full size on create, or the
size **delta** on update — charged to the item's **owner**, not whoever is
editing it (so a read-write collaborator's edit to a shared note draws
against the folder owner's quota, matching Joplin's own shared-item
accounting). Only a *positive* delta is checked against the quota
(`MaxTotalSize` if set, else the live `quota.default_max_total_size`
setting via §13.1); shrinking or no-op writes are never blocked. `Delete`
frees the bytes back (`AddUserTotalSize` with a negative delta). Exceeding
the quota returns `service.ErrQuotaExceeded`, mapped to **HTTP 413** at both
the sync API and the web editor — the same status class as an
individually-oversized item, so existing client retry/error handling
doesn't need special-casing.

### 13.4 `internal/metrics`

`metrics.New(activeSessionsFunc)` registers on a fresh
`prometheus.NewRegistry()` (not the global default registry, so nothing
outside this package can accidentally pollute or read it):
`noplin_http_requests_total`/`_request_duration_seconds` (by handler, route
class, method, status — both `internal/api` and `internal/web` call
`ObserveHTTP` from their top-level `ServeHTTP`), `noplin_sync_item_uploads/
downloads_total`, `noplin_reconciler_passes_total`/`_pass_duration_seconds`
(§9.3's `Schedule` invokes an `onPass` callback), `noplin_backup_last_run_
timestamp_seconds`/`_last_status` (§backup), `noplin_db_up` (by driver),
`noplin_active_sessions` (a `GaugeFunc`, evaluated at scrape time — only
registered if a session-count function is supplied). Every method is
nil-receiver-safe, so callers never need to guard a possibly-nil `*Metrics`.
`Handler(token)` wraps `promhttp.HandlerFor`; an empty token means no auth,
a non-empty one requires `Authorization: Bearer <token>` compared with
`crypto/subtle.ConstantTimeCompare`. `cmd/noplin/serve.go`'s `serveMetrics`
runs this on its **own** `http.Server{Addr: cfg.Metrics.Listen}` — a
structurally separate listener from the main app, so there is no route-level
gate that could accidentally leak metrics onto the public port; the recorder
itself (`met := metrics.New(...)`) is always built regardless of whether the
endpoint is enabled, since building it is cheap and lets `SetDBUp`/backup/
reconciler instrumentation run unconditionally.

### 13.5 `internal/audit`

`audit.New(st, log)` (a nil store yields a no-op logger). `Record(ctx, actor,
actorEmail, action, target, detail, ip)` writes on
`context.WithoutCancel(ctx)` (so an early client disconnect doesn't lose the
row) and is **best-effort**: a write failure is logged and swallowed, never
propagated to fail the action being audited. Action constants cover login
success/failure/logout, the full 2FA lifecycle (enroll/disable/admin-reset/
admin-require), the full sharing lifecycle (create/invite/accept/reject/
unshare/publish/unpublish) plus the July-2026 additions
(`share.access_change`, `share.recipient_publish`, `share.note_user.invite`,
`share.note_user.remove`, `share.suspend`, `publish.anon_edit`,
`publish.restore_backup`, `publish.link_sent`), user admin actions (create/disable/enable/
password-reset, plus `admin.user.invite_sent`, `admin.user.force_reset`, and
the self-service `user.password_change`), settings/quota changes, SMTP
config/test, branding changes (Round 4, `BrandingChange`, §17.4), migration
runs, JEX imports, and the backup/audit maintenance trio (`backup.run`,
`backup.schedule_change`, `audit.trim`).
(`SetupConfigured` is declared but never actually called anywhere — the setup
wizard itself doesn't audit-log its own completion; a minor gap.) Schema is
append-only (§3.12), and `handleAdminAudit` (`internal/web/admin_platform.go`)
paginates it with a keyset `before`-id cursor rather than `OFFSET`, so
pagination stays correct (and cheap) even as new rows are appended between
page loads.

The one deliberate exception to append-only is `handleAdminAuditTrim`
(`admin_platform.go`), which **archives-then-deletes** entries older than an
admin-chosen age (floor 7 days, server-enforced — recent activity always
stays queryable). `Logger.Export` streams every row older than the cutoff
(batches of 500, oldest-id first) as JSON Lines — one `model.AuditEntry` per
line — into a `<UTC yyyymmdd-hhmm>.auditlog` file created `O_EXCL` mode 0600
in `backup.dir` (a same-minute collision retries with a numeric suffix;
`O_EXCL` also defeats planted symlinks), and returns the highest exported
id. Only after fsync+close does `Logger.DeleteThrough(cutoff, maxID)` remove
rows, bounded to the archived id range so rows appended mid-trim can never
be deleted un-archived; a delete failure after a durable archive is safe to
re-run (duplicate archive rows, never loss). The trim records `audit.trim`
with the archive filename as target. It works on every backend
(`AuditBefore`/`DeleteAuditBefore` are portable SQL), and `backup.Prune`
only matches `noplin-*.sqlite[.gz]`, so `.auditlog` archives are never
retention-pruned.

### 13.6 `internal/clientip`: trusted-proxy client-IP resolution

`Trust{nets []*net.IPNet, count int}`, built by `NewTrust(cidrs,
trustedProxyCount)`. Its zero value trusts nothing (headers always ignored —
the secure default). `From(r)`: resolve the direct peer from `RemoteAddr`;
if the peer isn't trusted, return it immediately **without even inspecting**
`X-Real-IP`/`X-Forwarded-For` (so an untrusted client can't just claim to be
someone else). Two, mutually exclusive trust modes:

- **CIDR allowlist** (`trusted_proxies`) — a peer is trusted only if it
  matches a listed CIDR; when trusted, the `X-Forwarded-For` chain is walked
  **right to left**, returning the first entry that is *not itself* one of
  the trusted proxy CIDRs (so a chain of nested trusted proxies is skipped
  past correctly to the real client).
- **Count** (`trusted_proxy_count`) — trust is unconditional (any peer is
  trusted — the operator is asserting "there are always exactly N trusted
  hops in front of me"), and the client is read as the `X-Forwarded-For`
  entry exactly `N` positions from the right, regardless of what address
  it is. Useful when proxy IPs aren't enumerable as CIDRs (e.g. a cloud
  load balancer with a rotating IP pool).

With neither configured (the default), proxy headers are never honored and
`RemoteAddr` is always used — safe, but wrong for essentially every
reverse-proxy deployment, so an operator must set one mode or the other (see
`deploy/nginx-noplin.conf`'s trusted-proxy comment block). Consumed by both
login rate limiters (`internal/api/limiter.go`, `internal/web/limiter.go`)
and the audit log's `ip` field.

### 13.7 Web JEX import and export

`GET/POST /import` (`internal/web/import.go`), gated by the live
`feature.web_jex_import` setting, calls the **identical**
`internal/jex.Import` the CLI's `noplin import` uses — same id remapping
(fresh ids on every import, so re-importing the same archive is always
additive), same folders→resources→notes→tags→note_tags ordering, same
per-type result summary. The only behavioral difference from the CLI: web
import always targets the **currently logged-in user's own account** (no
`--email`-style target selection), and the upload is spooled to a
private (`0600`) temp file rather than held fully in memory. Size is capped
by `jex.max_import_bytes` via the same `MaxBytesReader` mechanism `ServeHTTP`
applies to every other web route (§ Security notes), just with a larger,
route-specific limit.

**Web export** (Round 3) is the mirror of import, but scoped rather than
whole-account: `GET/POST /export` plus the browser-support endpoints, gated by
`feature.web_jex_export`, in `internal/web/export.go` — see §11.6 for the full
flow (scope resolution, the server-streamed vs. browser-decrypted paths, and
the per-user one-at-a-time guard). The CLI `noplin export` remains the tool for
a whole-account, any-account operator export streamed to a file/stdout; the web
export is self-service and scoped to the caller.

---

## 14. Notes and inconsistencies observed

Observations from a full read of the code. Items 1, 4 and 6 from the original
Round 1 review have since been fixed (login timing now compares against a
real precomputed bcrypt hash; the limiter's dead parameter was removed;
backups run on the reader pool so the single writer connection is never
blocked). Round 2 fixed one more (item 5, below) and resolved the sharing/
E2EE/multi-database gaps this document used to list as future work (§6), and
Round 3 fixed item 8 (browser-side folder-share key sealing now populates
`share_users.master_key` end to end — §11.5). The rest are recorded for future
attention:

1. **Two serial parsers with divergent leniency.** `serial.ParseProps`
   (upload path) rejects keys containing whitespace and splits strictly on the
   last `\n\n`; `serial.ParseDoc` (web/JEX path) trims keys and treats any
   whitespace-only line as the boundary. The same content could parse
   differently through the two paths at the margins.
2. **`mergeChangeType` delete→create branch is effectively unreachable for
   real data.** `service/items.go` gives a re-created item a *new* `item_id`
   (the old item was deleted, so `existing == nil`), and compression keys on
   `item_id`, so a `delete` then `create` for the same `item_id` doesn't arise
   from the normal write path; the branch is defensive only.
3. **Session `updated_time` is never updated.** Expiry is fixed from
   `created_time` (matching the official server's non-sliding 12h sessions);
   there is no `UpdateSession`, so the `updated_time` column is effectively
   write-once.
4. **Folder cycles are dropped from the tree.** `web.buildTree` attaches each
   node to its parent if present; a parent/child cycle would leave both nodes
   off the root list and thus invisible in the sidebar (a corrupt-data edge
   case, not reachable via normal use).
5. **Login rate-limit window is now genuinely configurable (Round 2 fix).**
   Round 1's `newLoginLimiter(max, _)` silently ignored its second argument
   and hardcoded a 15-minute window regardless of what was passed in. Round 2
   fixes this: both `internal/api/limiter.go` and `internal/web/limiter.go`
   now store and use the passed `window`, fed from
   `security.login_max_attempts`/`security.login_window` (§ Configuration).
   The two implementations remain intentionally duplicated rather than
   factored into a shared package (`web/limiter.go`'s doc comment: "keeping
   the web package self-contained") — that duplication itself is not a bug,
   just a standing maintenance note: a future change to one must be mirrored
   in the other by hand.
6. **`internal/store/store.go`'s package doc is stale.** It still reads "The
   SQLite implementation lives in store/sqlite" (§6, §8) — that package was
   replaced by the dialect-agnostic `internal/store/sqldb` in Round 2, which
   now serves all three backends. A one-line fix, noted here since it's the
   kind of doc drift this document itself exists to catch.
7. **`audit.SetupConfigured` is declared but never used.** The action
   constant exists (§13.5) but the setup wizard doesn't call
   `audit.Record` on completion — a first-run database setup leaves no audit
   trail, unlike every other admin-facing action in Round 2.
8. **Browser-side folder-share key sealing — fixed in Round 3.** The
   `share_users.master_key`/`GET /api/users/{email}/public_key` plumbing for
   wrapping an E2EE folder key to a recipient is now driven end to end by
   `app-share-e2ee.js` (seal on invite, owner re-seal, recipient unseal on
   accept), and the two wire bugs that had made it unusable by real clients
   (`public_key` returning the account id, `POST /api/shares` dropping
   `master_key_id`) were fixed alongside it. See §11.5. The one remaining
   limitation is that the web UI can *use* existing ppk keys but cannot
   *generate* a keypair — a user with no E2EE keys must run a Joplin client
   once first.
9. **`internal/serial`'s legacy timestamp-typing claim was wrong.** Older
   `testdata/FORMAT.md` / `EXPECTED.json` text said the four ISO timestamp
   fields come out of `BaseItem.unserialize` as strings; the pinned 3.6.2
   client actually yields numbers (those columns are INT). Round 3 corrected
   the spec and `serial.BuildJopItem` implements the number typing, verified
   live against `@joplin/lib` (§4's `jopitem.go`, §5's oracle). Noted because
   it's exactly the kind of spec drift a wire-compatibility change can hinge
   on — an item that decodes to the wrong value type would silently corrupt a
   delta-with-items client.

---

## 15. Server-side math and syntax highlighting rendering

Round 4's rendering goal was strict: LaTeX math and highlighted code had to
work on the public share page (§10.2), whose `publicCSP` carries no
`script-src` at all and never will. That ruled out any client-side rendering
library for the primary path, which is why both features are implemented as
goldmark extensions that emit plain, sanitized markup — MathML for math,
classed `<span>`s for code — indistinguishable from any other HTML the
template already produces.

### 15.1 `internal/mathext`: LaTeX as a goldmark extension

`mathext.New()` registers an inline parser and a block parser alongside
goldmark's GFM extension (`internal/web/web.go`'s markdown setup):

- **Inline** (`$x^2$`, or `$$x^2$$` for inline-but-display-styled math)
  triggers on `$`. `scanInlineMath` disambiguates it from ordinary prose: a
  `$` glued to a preceding word byte is currency (`cost a$5`), a lone `$`
  bracketing whitespace is currency too (`$5 or $6`), and a body containing a
  backtick is code, not math — none of the three become an equation. Goldmark
  itself suppresses the trigger after a backslash, so `\$` is never seen as an
  opener.
- **Block** (`\begin{env}...\end{env}`, or a `$$` fence spanning multiple
  lines) triggers on `$`/`\`. `\begin{env}` blocks track a `closed` flag so
  `Continue` recognizes the matching `\end{env}` (or the parse degrades to an
  unterminated block, rendered as literal source rather than guessed-at
  math — an equation that never got its closing tag should look broken, not
  silently wrong). A `$$` fence whose closing delimiter shares a line with the
  opener (`$$x^2$$` inline) is deliberately left to the *inline* parser
  instead — the block parser only claims a genuine multi-line fence.
- Both parsers hand their captured TeX string to `safeMathML` for rendering;
  neither parser itself touches HTML/MathML output.

### 15.2 `mathml.go`: why TreeBlood's output can't be trusted as-is

`safeMathML` calls `github.com/wyatt915/treeblood` (pinned v0.1.16) to turn
TeX into MathML, then **re-serializes that output from scratch** through an
element/attribute allowlist rather than passing it through. This isn't
defense-in-depth for a merely-untrusted library — TreeBlood's raw output is
concretely unsafe, verified case-by-case against v0.1.16 (see
`mathext_test.go`'s `TestSafeMathMLHostileInput`):

- `\text{<script>alert(1)</script>}` places its argument inside an `<mtext>`
  body **verbatim** — a live `<script>` element in the output.
- Attribute values (from `\color{}`, `\class{}`, `\textcolor{}`) are written
  without escaping, so a value like `red"><script>…` breaks out of its quoted
  attribute.
- The `\ce{}` (mhchem) code path emits raw, unescaped `<`/`>` as `<mo>` text.
- TreeBlood's own escaping — where it exists at all — only covers `<` inside
  the `<annotation>` TeX echo and inside single-character operators; nothing
  else is escaped, and nothing is validated against an element allowlist.

`sanitizeMathML` therefore treats TreeBlood's output as **untrusted input to
parse**, not as safe HTML to forward: it walks the parsed tree and re-emits
only elements in `allowedElements` (presentation MathML plus `<semantics>`)
and attributes in `allowedAttrs`, escaping every value itself. Three bounds
guard against a pathological or oversized formula: `maxTeXBytes` (10 kB
input), `maxMathMLBytes` (256 KiB output), and `maxMathMLDepth` (256 levels of
nesting — TreeBlood parses recursively, so unbounded nesting is a stack-depth
question as much as a CPU one). **Anything unexpected — a foreign element, a
parse failure, an oversized or over-deep result — fails closed**: `safeMathML`
falls back to `mathFallback`, which HTML-escapes the original TeX source into
a `<code class="math-fallback">` span rather than emitting anything from
TreeBlood at all. `TestSafeMathMLNeverPanics` fuzzes this boundary; the
allowlist/fallback behavior is asserted directly by
`TestSanitizeMathMLRejects`/`TestSanitizeMathMLKeepsMath`/
`TestSafeMathMLFallback`.

**Log injection via stdout (`cmd/noplin/serve.go`).** TreeBlood recovers its
own internal parse panics (a real fraction of malformed input triggers one)
but, on the way, prints the panic **and the offending TeX** to `os.Stdout` —
attacker-chosen text landing in whatever collects the process's stdout
(journald/docker logs on a typical deployment). This has nothing to do with
the MathML sanitization above (it happens whether or not the formula would
have rendered safely) and can't be fixed from `internal/mathext` — TreeBlood
does the printing internally. `cmdServe` mitigates it at the boundary
instead: before request handling starts, it reopens `os.Stdout` onto
`/dev/null`. Noplin never writes application logs to stdout on purpose (the
logger is stderr-only), so this costs nothing and closes the injection
channel wholesale; a real fix still needs a TreeBlood patch upstream.

### 15.3 Syntax highlighting: chroma, classes only

Fenced code blocks are highlighted via `goldmark-highlighting/v2` wrapping
`github.com/alecthomas/chroma/v2`, configured with `WithFormatOptions(
chromahtml.WithClasses(true))` — chroma **never** emits inline `style=""`
attributes, only class names, which is what lets the same markup render
correctly regardless of which CSP applies. `internal/web/chroma.go` generates
the stylesheet for one fixed style (`chromaStyleName = "github"`) once at
process start (`buildChromaCSS`, cached as both a string and a `[]byte`) —
never per-request, and never from anything user-supplied. The authenticated
UI fetches it from `GET /css/chroma.css`; the public share page, which has no
`/static` route to fetch from, gets the same generated CSS inlined into its
own `<style>` block as a `template.CSS` (§10.2). One generation path, two
delivery mechanisms, so the two surfaces can never drift out of sync with
each other.

### 15.4 The client-side rendering pipeline (`render.js`)

Everywhere a note is rendered **after** the browser already has decrypted
plaintext — E2EE notes (`app-e2ee.js`, §11) and the live-preview editor's
rendered widgets (§16) — goes through a second, independent pipeline:
`internal/web/static/render.js` (`window.NoplinRender`). Ordering is the
load-bearing decision, spelled out in the file's own header comment:

```
markdown --marked--> HTML with INERT math placeholders --sanitize--> DOM,
then enhance() upgrades placeholders via Temml and code blocks via hljs.
```

Math is tokenized into inert placeholders **before** the HTML is sanitized,
so the sanitizer (a blocklist-tags-plus-attribute-scrub walk, moved here from
where `app-e2ee.js` used to keep its own copy) never has to reason about
generated MathML content, and `marked` never gets a chance to mangle raw TeX
as emphasis/emphasis-adjacent syntax first. [Temml](https://temml.org/)
(vendored, MIT, §4's `static/` vendoring note) and
[highlight.js](https://highlightjs.org/) (vendored, BSD-3-Clause, same
`github` theme as the server-side chroma style) then run against the live,
already-sanitized DOM, converting text content only — neither library is
ever handed a raw string to turn into `innerHTML`. The two pipelines
(server-side goldmark/chroma, client-side marked/Temml/hljs) independently
implement the **same delimiter rules** so a note looks identical regardless
of which one rendered it; `testdata/render/conformance.mjs` runs `render.js`
under Node (loaded into a `vm` context against the real vendored
`marked.min.js`, since the file is a browser IIFE with no module system) and
asserts on the HTML the tokenizer/renderer pipeline produces. Its own header
comment is explicit about scope: a hand-rolled `document`/`NodeFilter` stub
makes `sanitize()` an identity pass-through in this harness (no real DOM tree
to walk), so the tag/attribute-scrub itself is covered by Go tests instead
(`internal/web/render_test.go`'s `TestHostileMathIsInert`) against the
policy-identical server-side sanitizer. Like the E2EE/RSA/export conformance
scripts (§5) it has its own target, `make test-render` (a no-op when node is
absent); unlike them it is not also shelled out to from a Go test, so plain
`make test` does not cover it — run `make test-render` in CI alongside it.

---

## 16. The live-preview editor

Round 4 replaces the third-party EasyMDE editor with a first-party
CodeMirror 6 bundle, `window.NoplinEditor`, sourced at `tools/noplin-editor`
and vendored as a **built, committed artifact**
(`internal/web/static/vendor/noplin-editor/noplin-editor.min.js`) rather than
built at server-build time.

### 16.1 Why the bundle is committed, not built on demand

`make build` and the running server binary have never needed Node — the
whole point of the pure-Go, `CGO_ENABLED=0` toolchain (§1). Requiring Node to
produce a JS bundle at build time would break that property for everyone who
just wants to build and run Noplin. Instead, `internal/web/static/vendor/
noplin-editor/noplin-editor.min.js` is built offline with esbuild and checked
into git like the other vendored libraries; `go:embed` picks it up like any
other static asset, and the server never has an opinion about how it got
there. `make editor` (new Makefile target) reruns `npm ci && npm run build`
in `tools/noplin-editor` and is a no-op (exit 0) when `node` isn't installed
— it exists purely for whoever next changes the editor's source, documented
in `internal/web/static/vendor/noplin-editor/BUILD.md` alongside the exact
esbuild invocation, the pinned toolchain versions (node v20.19.5, esbuild
0.25.12) and the full dependency table (all MIT: `@codemirror/*`, `@lezer/*`,
`crelt`, `style-mod`, `w3c-keyname`). `@codemirror/language-data` is
deliberately **not** bundled — it would inline a grammar per language for
syntax highlighting inside the editor itself, which the design doesn't need:
fenced-code *source* stays monospace while editing, and the *rendered*
code-block widget reuses highlight.js (§15.4) instead of a second highlighter.

### 16.2 Obsidian-style live preview (`livePreview.js`)

The editor doesn't switch between a raw-text mode and a rendered-preview mode
— every construct is either **rendered** or **revealed**, per-line, based on
where the selection currently is. A CodeMirror `ViewPlugin` recomputes
decorations over the visible viewport (not the whole document) on every
doc/selection/viewport change, so cost tracks what's on screen rather than
note size. Reveal rules are boundary-inclusive by design (`touchesRange`/
`touchesLines`): a cursor sitting immediately before or after a construct —
not just inside it — reveals its source, which is what makes keyboard-only
navigation (arrow keys) work without a construct trapping the cursor inside
rendered output. Constructs handled: headings, emphasis (bold/italic), links,
images (`safeImageURL` mirrors the server-side `markdown.go` policy: same-doc
relative, `http(s)`, and raster `data:image/*` only — anything else renders
as no image, both sides agreeing on what's safe), tables, fenced code
(rendered via highlight.js, §15.4), inline/display math (rendered via Temml,
§15.4), and task-list checkboxes (interactive — clicking one toggles the
Markdown `[ ]`/`[x]` in place).

### 16.3 Chrome: toolbar and progressive enhancement

The toolbar (`toolbar.js`) is a Joplin-style row of icon buttons built from
hand-authored SVG path data (`icons.js`, feather-style, 24×24 viewBox) via
`createElementNS` — no `innerHTML`, no icon font, nothing that needs a
relaxed CSP or an external font request. Commands (`wrapWith` and friends)
toggle Markdown delimiters around the current selection, unwrapping if
they're already present. `@codemirror/lang-markdown`'s
`insertNewlineContinueMarkup` gives list continuation (Enter inside a list
item continues the list; a second Enter on an empty item ends it) for free.

**Progressive enhancement is structural, not incidental.** `attach()`
upgrades a plain `<textarea>` that stays in the form as the actual value
carrier — the editor mirrors *into* it rather than replacing it — so a note
still saves correctly with JavaScript disabled, or if the bundle fails to
load for any reason; this is the same textarea-first pattern `app.js` used
for EasyMDE before it, just with a different library underneath.

### 16.4 The unsaved-changes guard

`attach()` tracks `lastSaved` (the content last accepted by the server, or by
the E2EE save path) and compares it against the live document on every
`beforeunload`, calling `e.preventDefault()`/setting `e.returnValue` (required
by Chrome for the confirmation prompt to actually appear) whenever they
differ. `setValue(text, markClean)` and `markClean()` are the two ways this
gets disarmed: an ordinary form save re-renders the page (a fresh `attach()`
call resets `lastSaved`), while the E2EE save path (`app-e2ee.js`) stays on
the same page after an async fetch, so it calls `editor.markClean()`
explicitly on success — "saved: disarm the leave-page guard" — rather than
relying on a navigation that never happens.

---

## 17. Branding: admin-configurable app name, logo, and favicon

Round 4 lets an admin replace "Noplin" with their own product name and
upload a logo/favicon, everywhere the product identifies itself: the UI
chrome, the public share page footer, and outbound email.

### 17.1 Why binary assets got a new table instead of `settings`

`settings.svalue` is `TEXT`, which every one of the three supported dialects
treats as a text encoding (UTF-8/UTF-16, depending on backend) — an arbitrary
binary blob (a PNG, typically) either fails to round-trip through that
storage class or gets silently corrupted on re-encoding, and browsers'
comfortable TEXT-column payload sizes sit well below a reasonable logo
upload. Migration `0007_branding.sql` (all three dialect trees:
`internal/db/migrations/{sqlite,postgres,mysql}/0007_branding.sql`) instead
adds a dedicated `setting_blobs` table — `skey` (primary key, e.g.
`"branding.logo"`/`"branding.favicon"`), `mime`, `content` (`BLOB`/`BYTEA`/
**`MEDIUMBLOB`** — MySQL's plain `BLOB` caps out at 64 KiB, too small for the
512 KiB logo limit), and `updated_time` — keeping the small, frequently-read
`settings` table free of large rows while still surviving a redeploy and
working identically across backends. `internal/store/sqldb/settingblobs.go`
implements the `store.Q` methods (`SettingBlobGet`/`Set`/`Delete`) against
this table per-dialect; `internal/store/storetest` exercises all three
through the usual conformance suite (§8.5).

### 17.2 Serving: `branding.go`

`GET /branding/logo`, `GET /branding/favicon`, and `GET /favicon.ico` (an
alias for the favicon route, since browsers request that path unconditionally)
are unauthenticated — the login page and every page's `<head>` render these
before any session exists. `serveBrandingAsset` reads the stored blob and
falls back to an embedded default (`static/branding/default-logo.svg`/
`default-favicon.svg`, read once at startup via `staticFS.ReadFile` — a
missing embed is a packaging bug, so it panics rather than degrading into a
500 on every request) when nothing has been uploaded, so the product **never**
renders with a missing logo or favicon. Caching is a strong `ETag` keyed on
the asset's **version setting** (`branding.logo_version`/`_favicon_version`),
not on any one blob's `updated_time`, so the tag tracks the *active
selection* across the multi-slot gallery (§17 gallery) and a reset back to the
default is cache-correct. Those version keys double as the cache-busting
`?v=` query parameter for the `<img>`/`<link>` tags elsewhere in the
templates, so a page render never has to touch the blob table to know whether
the asset changed. `bumpBrandingVersion` advances the version on every
upload/select/reset and is **strictly monotonic** — it is a unix-ms timestamp
forced to `previous+1` on a same-millisecond collision, so two changes within
one millisecond can never produce the same ETag (which would otherwise hide
the second change behind a stale `304`). Served with
`Cache-Control: public, max-age=86400`.

**A directly-navigated SVG gets its own CSP.** `brandingAssetCSP =
"default-src 'none'"` overrides the app-wide policy on these routes
specifically: an SVG opened as a top-level document (not embedded as an
`<img>`) creates its own browsing context and is subject to its *own* CSP,
not the page that linked to it. Because `svgclean.Clean` (§4, §17.3) already
strips both `<style>` elements and inline `style=""` from anything an admin
uploads, and the two bundled defaults use only presentation attributes, this
single directive is airtight — an SVG that can carry neither script nor any
styling reaching outside the document has nothing left to do.

### 17.3 Upload validation: sniff, then sanitize, never trust the declared type

`POST /admin/branding/{asset}` (admin-only) never trusts the upload's
declared `Content-Type`: it reads at most `MaxBytes+1` (512 KiB logo / 128
KiB favicon, so an oversize upload is detected without ever buffering
meaningfully past the cap) and sniffs the actual bytes with
`http.DetectContentType`. Raster sniffs (`image/png`, `image/jpeg`,
`image/webp`, plus `image/x-icon`/`image/vnd.microsoft.icon` for the favicon
slot only) are stored verbatim. Anything that sniffs as XML/text-like
(`text/xml`, `text/plain`, `text/html`, or the `DetectContentType` catch-all
`application/octet-stream` — which is what an SVG with no `<?xml` prologue
and no leading comment sniffs as) is **attempted** as SVG: it goes through
`internal/svgclean.Clean` (§4), and only the sanitizer's own success or
failure decides whether it's accepted — the sniff was never trusted as proof
of SVG-ness on its own, `svgclean.Clean` rejecting malformed or non-single-
root-`<svg>` XML is the actual gate. Anything else is rejected with the
sniffed MIME type surfaced in the flash message. `validateAppName` bounds the
`branding.app_name` override separately: trimmed, ≤64 runes
(`maxAppNameRunes`), no control characters; an empty result after trimming is
treated as "reset to default" rather than an error.

### 17.4 Where the app name shows up

`h.appName()` (`branding.go`) resolves `settings.BrandingAppName` with
`"Noplin"` as the config-less default, and is threaded everywhere the
product previously hardcoded its name: page titles and the nav brand link
(authenticated UI), the public share page footer and favicon link
(`renderPublic` populates `AppName`/`FaviconVersion` on every response, §10.2,
§15.3), and `internal/email/messages.go`'s `SendPasswordReset`/
`SendShareInvite`, which both gained an `appName` parameter used in their
subject line and body text (§12.6). Every branding change — app name, logo,
or favicon, including a reset — is recorded via `audit.BrandingChange`
(§13.5), with the asset name and, for uploads, the stored MIME type and byte
size as the detail string.

## 18. July 2026 sharing batch: person-to-person note shares, recipient publishing, anonymous editing, password policy

Added in one feature train (migration `0009_sharing_and_account_policy.sql`
in all three dialects). The full user-facing description is in README
"Sharing & publishing" and "Admin dashboard"; this section records the
invariants an implementer must not regress.

### 18.1 Web-only note-user shares (`model.ShareNoteUser = 100`)

A single note shared person-to-person, visible **only** in the web UI. The
share reuses the `shares` + `share_users` tables with `type = 100`
(deliberately far outside Joplin's ShareType values), `note_id` set,
`folder_id` empty, and the membership created `ShareAccepted` (no invite
step).

**The never-on-the-wire invariant.** These shares must not be observable by
or influence sync clients. That is enforced twice over:

- *By construction*: `Shares.ShareNoteWithUser` creates **no `user_items`
  rows, no item `share_id` stamps and no change-log rows** — nothing enters
  any delta.
- *By filter/hardening* (each site carries a comment and a test):
  1. `Shares.SharesFor` drops type-100 rows (owned half of `GET /api/shares`).
  2. `Shares.IncomingInvitations` skips non-folder shares — one filter
     covering the participated half of `GET /api/shares`, `GET
     /api/share_users`, and the web invitations panel.
  3. `GET /api/shares/{id}` already answers 404 (PublicNoteShare is type-1
     only); pinned by test.
  4. `Shares.Respond` structurally refuses non-folder memberships.
  5. The reconciler's repair pass skips non-folder shares (pre-existing).
  6. **Stamping hardening**: `canWriteItem`, `canCreateInShare` and
     `audienceForShare` treat any non-folder share as absent, so a malicious
     sync client stamping items with a type-100 (or type-1) share id gains
     neither write access nor a fan-out audience.

Web access goes through `web.resolveNoteForViewer`: the normal access-scoped
read first (unchanged), then the fallback — an accepted type-100 membership
naming the note, with the item re-loaded under the *owner's* scope (fail
closed on deletion) and encrypted notes excluded. Recipient writes are
handler-authorized (`su.CanWrite`) and applied **as the owner** through
`Items.Save`, so they sync normally and quota charges the owner. A
write-capable recipient may only edit prose: `handleNoteSave` rejects an edit
that introduces a `:/<id>` resource reference the note did not already carry
(`addsResourceRef`), so a recipient cannot pull an unrelated owner resource
through the reference-gated `/resources/{id}` route. Recipient resource access
(the `/resources/{id}` fallback, `noteShareResource`) is granted only for
resources **referenced** by a shared note. Empty type-100 shares are reaped
when their last membership goes, and `Items.Delete` drops the share (and its
memberships) when the note itself is deleted.

### 18.2 Recipient publishing (`shares.allow_recipient_publish`)

Folder-share opt-in letting accepted recipients publish the share's
unencrypted notes for **reading**. The publish row is owned by the recipient
(idempotency via `ShareByNote` is per-publisher, so owner + recipient links
coexist). Only the note's OWNER may enable anonymous editing on a link —
`PublishNote` refuses `allowAnonymousEdit` from any non-owner publisher, so a
recipient (even a write-capable one) cannot delegate public write access the
owner never opted into. The note's owner sees every link over their item
(`ShareInfo.NoteShares`, ItemID-filtered — jop ids can collide across
accounts) and may delete recipient links via the widened `DeleteShare`.
`revokeRecipientPublishes` tears recipient links down on
leave/removal/reject/unshare/opt-out.

Serving is bound to the share's immutable `ItemID`, never a re-resolution by
`(owner, jop_id)`: `Shares.ServableNote` loads the item by `ItemByID(ItemID)`,
guards `it.JopID == share.NoteID`, and for a recipient publish re-checks the
live permission (`mayPublishItem`). This is what makes revocation continuous
AND blocks a publisher from steering a link onto another owner's note by
publishing a colliding decoy item and then deleting it — `ItemByJopID` is
access-scoped and ambiguous across owners, so re-resolving by jop id would
drift; keying on the primary-key `ItemID` cannot. The resource route resolves
the served note the same way, then the resource under the note owner's
namespace, streaming the blob from the resource owner's namespace.

### 18.3 Anonymous editing (`shares.allow_anonymous_edit` + `share_edit_backups`)

Public publish links can opt into zero-JS body-only editing
(`GET /shares/{id}/edit`, `POST /shares/{id}/save`; the strict no-script
public CSP is unchanged). The save path re-runs every view gate, is
rate-limited per IP and per share *before* any lookup, CAS-guards on
`base_updated_time` (`Items.SaveIfUnchanged`), and applies the edit as the
note's owner. The one-row-per-share undo slot (`share_edit_backups`) holds
the last *owner-authored* content: a snapshot is taken only when the current
`updated_time` differs from the slot's `source_updated_time` (= the stamp of
the last anonymous edit), so consecutive anonymous edits preserve the
owner's version. The slot cascades away on unpublish/revocation and is
restorable via `POST /notes/{jopID}/restore_backup` (publish-owner-only via
viewer-scoped `ShareByNote`; the write re-enters `Items.Save` under the
session user, so normal write authorization applies).

### 18.4 Password policy (`users.must_change_password`)

Admin-issued temporary passwords (16 alphanumerics, crypto/rand, emailed —
or flashed exactly once when SMTP is off; permanent passwords are never
emailed). While the flag is set: the web `authed` middleware confines the
session to `/account/password` (+ logout), running **before** the forced-2FA
gate with overlapping exemptions so the two flags cannot redirect-loop; and
`service.Auth.Login` (the sync-API path) returns
`ErrPasswordChangeRequired`, mapped to a 403 telling the user to finish the
web flow — the emailed credential can never mint sync sessions. The flag
clears on any successful self-service change (`/account/password`, which
also revokes other sessions and re-issues the current one) or emailed token
reset. Failed current-password attempts on the change form draw on the same
per-account limiter budget as login.

### 18.5 Publish-password recoverability and link mailing

`shares.password_plain` stores the publish password for owner-only reveal
(`?reveal=1` on the note page — a safe GET: no state change, `no-store`,
global `Referrer-Policy: strict-origin`), **sealed at rest with the server
key** rather than as cleartext: `service.Shares` seals it through an injected
`SecretSealer` (AES-GCM, `enc:` prefix) — the identical mechanism used for the
SMTP password — and unseals on reveal. A legacy unsealed (pre-sealing) value
is read transparently and re-sealed on the next publish. The sync API never
populates this column at all (only the bcrypt hash), so a link published from
a Joplin client has nothing to reveal. The bcrypt `password_hash` remains the
verification credential and the unlock-cookie HMAC input; blank republish
clears both. `POST /notes/{jopID}/send_link`
mails the public URL (≤10 validated, deduped addresses per send; per-user
`LinkSendActorKey` budget; fixed subject with title/password confined to the
body; optional password inclusion only when `password_plain` exists;
audited `publish.link_sent`).

### 18.6 Note width settings

`notes.max_width_default` (600–3840 px, default 1200) and
`notes.max_width_allow_override` drive a `--textcap` CSS variable emitted as
an inline style on `<main>` (always an integer — no user string reaches the
attribute). `users.max_note_width` (0 = no override) applies only while the
admin allows overrides; the public page always uses the server default.

### 18.7 Share suspension (`shares.suspended`, migration `0010`)

A follow-on to the batch: an owner can **pause** a share and later **resume**
it without tearing it down. `shares.suspended` (default `0`/active) is an
owner-set flag on the share's own row; every setting and recipient survives a
pause, and enforcement is purely at **read time** — no rows are deleted and no
sync-side state changes. `service.Shares.SetSuspended` is owner-only and
refuses anything that isn't a type-1 publish link or a type-100 note-user
share (folder shares have no suspend semantics); re-publishing a note
(`PublishNote`) clears any pause, and each toggle records `audit.share.suspend`
(`web.handleShareSuspend`, `POST /shares/{id}/suspend`).

The two share types have distinct read-time chokepoints, and suspension gates
each at exactly the point the batch already funnels access through:

- **Type 1 (public link):** `service.PublicNoteShare` returns `(nil, nil)` for
  a suspended row, so it is indistinguishable from a non-existent link. Because
  that method is the single resolver behind the public page, the unlock and
  resource routes, the anonymous-edit routes, and the no-session `GET
  /api/shares/{id}` (§10.1–§10.2), the one check covers every anonymous entry
  point — a paused link 404s exactly like an unpublished one.
- **Type 100 (person-to-person note share):** the three store queries that
  resolve a recipient's access all carry `AND s.suspended = ?` —
  `NoteShareForViewer` (the recipient's note view), `NoteUserSharesForViewer`
  (the **Shared with me** listing), and `CountNoteSharesToViewer` (its badge
  count) — so a paused share vanishes from the recipient's sidebar and note
  view together, without inflating the count. Type-100 shares create no
  `user_items`, item `share_id` stamps, or change-log rows (§18.1), so
  suspension needs **no** sync-side (reconciler/delta) work at all — the
  read-time filters are the entire mechanism.
