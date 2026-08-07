# Noplin Server — migrating between database backends

Noplin supports three database backends — **SQLite** (the default, embedded),
**PostgreSQL**, and **MySQL/MariaDB** — and can move an existing server
between any two of them with the built-in `noplin db copy` command. The copy
is **full fidelity**: every user (including password hashes, 2FA enrollment
and recovery codes), every note and attachment blob, all folder shares and
publish links, sessions, runtime settings, branding assets, the audit log,
and — critically — the change log with its exact `counter` values, so
connected Joplin clients keep their sync cursors and do **not** re-download
everything after the switch.

This document covers the full migration matrix for both installation styles:

| From \ To      | SQLite | PostgreSQL | MySQL/MariaDB |
|----------------|--------|------------|---------------|
| **SQLite**     |   —    | [systemd](#sqlite--postgresql) / [docker](#sqlite--postgresql-docker) | [systemd](#sqlite--mysqlmariadb) / [docker](#sqlite--mysqlmariadb-docker) |
| **PostgreSQL** | [systemd](#postgresql--sqlite) / [docker](#postgresql--sqlite-docker) |   —    | [systemd](#postgresql--mysqlmariadb) / [docker](#postgresql--mysqlmariadb-docker) |
| **MySQL/MariaDB** | [systemd](#mysqlmariadb--sqlite) / [docker](#mysqlmariadb--sqlite-docker) | [systemd](#mysqlmariadb--postgresql) / [docker](#mysqlmariadb--postgresql-docker) |   —    |

Every direction is exercised by the automated test matrix
(`internal/db/copy_test.go`, run via `make test-pg` / `make test-mysql`)
against real PostgreSQL and MariaDB servers with a simulated note database.

If you only need to move *some users' notes* — or you are fine with clients
doing a full re-sync — the lossy [JEX fallback](#fallback-per-user-jex-exportimport)
at the end works between any pair without touching SQL at all.

## Contents

- [Before you start](#before-you-start)
- [The `noplin db copy` command](#the-noplin-db-copy-command)
- [systemd install: migration runbooks](#systemd-install-migration-runbooks)
- [Docker install: migration runbooks](#docker-install-migration-runbooks)
- [Verifying the migration](#verifying-the-migration)
- [Fallback: per-user JEX export/import](#fallback-per-user-jex-exportimport)
- [Rolling back](#rolling-back)
- [Troubleshooting](#troubleshooting)

## Before you start

Five facts determine whether a migration goes smoothly. Read them once; each
runbook below assumes them.

**1. The server must be stopped during the copy.** `db copy` takes no locks
against a live server; a client syncing mid-copy would leave the target
missing rows. Stop the service (`systemctl stop noplin` /
`docker compose stop noplin`), run the copy, verify, then start it again.
The copy never writes to the source, so the old database remains intact
whatever happens.

**2. `data_dir` is not the database — it must survive the migration.**
`data_dir` (`/var/lib/noplin` under systemd, `/data` ↔ the mounted host
directory under Docker) holds more than the SQLite file:

- `secret.key` — the AES key that encrypts stored TOTP secrets and the
  bootstrap file. It is **not** stored in the database. Delete it and every
  user's 2FA breaks after the migration, on any backend.
- `bootstrap.json.enc` — see the next point.
- `noplin.sqlite` (+ `-wal`/`-shm`) — only when the backend is SQLite.

Migrating the database engine never involves deleting `data_dir`.

**3. `bootstrap.json.enc` silently overrides your `[db]` config.** If the
first-run setup wizard was ever used, `<data_dir>/bootstrap.json.enc` holds
the driver/DSN chosen there, and **it wins over `config.toml` and
`NOPLIN_DB_*` environment variables on every boot and for every CLI
command**. This is the number-one migration trap: you switch the config to
the new database, everything looks right, and the server quietly keeps using
the old one. After a copy, either pass `--update-bootstrap` to `db copy` (it
rewrites the file to point at the target) or delete the file. If the file
does not exist, nothing to do.

**4. The built-in backup scheduler is SQLite-only.** It snapshots via SQLite
`VACUUM INTO`. When migrating *to* PostgreSQL or MySQL, disable it
(`[backup] enabled = false` / `NOPLIN_BACKUP_ENABLED=false` — the Docker
compose variants already do) and use `pg_dump` / `mariadb-dump` instead.
When migrating *to* SQLite, re-enable it.

**5. Take a backup first, and use the same binary version on both ends.**
`db copy` refuses to run if source and target schema versions differ, and it
migrates the target with the schema embedded in the binary that runs it — so
just use one up-to-date `noplin` binary for everything. Backup runbooks:
[README “Backups”](README.md#backups) (systemd/SQLite) and
[DOCKER.md “Backup & restore”](DOCKER.md#backup--restore-all-three-databases)
(all three engines under Docker).

## The `noplin db copy` command

```
noplin db copy --config <file>
               --to-driver <sqlite|postgres|mysql>
               --to-dsn <dsn-or-sqlite-path>
               [--to-password <pw> | --to-password-file <path>]
               [--dry-run] [--force] [--yes]
               [--batch-rows <n>] [--update-bootstrap]
```

| Flag | Meaning |
|------|---------|
| `--config` | Source config, resolved exactly like `serve`/`db status` — including the `bootstrap.json.enc` overlay, so the source is always *the database the server actually uses*. Optional; defaults + `NOPLIN_*` env apply without it (that is how the Docker image runs). |
| `--to-driver` | Target engine: `sqlite`, `postgres`, or `mysql` (MariaDB uses `mysql`). Required. |
| `--to-dsn` | Target DSN. For `sqlite` this is the **file path** of the target database. Required. |
| `--to-password` / `--to-password-file` | Target DB password, supplied separately so the DSN can stay password-free (mutually exclusive; not for sqlite targets). |
| `--dry-run` | Connect both sides, print schema versions, how many migrations the target needs, and per-table source row counts — then exit without writing. |
| `--force` | A target that already contains data is refused by default; `--force` wipes it first. The wipe happens inside the copy, never on a dry run. |
| `--yes` | Skip the interactive `[y/N]` confirmation (for scripted runs). |
| `--batch-rows` | Rows per insert batch (default 500; batches also flush early around 4 MiB of blob data). Only worth touching if your MySQL server has a lowered `max_allowed_packet`. |
| `--update-bootstrap` | If `bootstrap.json.enc` exists, rewrite it to point at the target after a successful copy (see [Before you start](#before-you-start), point 3). |

What it does, in order: migrates the target to the current schema → verifies
source and target schema versions match → refuses a non-empty target (unless
`--force`) → streams every table across in batched transactions, converting
value representations between engines (blobs, booleans, collations) while
preserving values exactly → advances the target's auto-increment sequences
past the copied `changes.counter` / `user_items.id` / `audit_log.id` maxima
so new writes cannot collide with copied history → re-counts every table on
both sides plus two integrity cross-checks (total item content bytes,
change-log head) and exits non-zero on any mismatch.

DSN formats are the same ones `config.toml` takes (see
[README “DSN formats”](README.md#dsn-formats)):

```
postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable
noplin@tcp(127.0.0.1:3306)/noplin?parseTime=false&collation=utf8mb4_bin
```

The MySQL rules are enforced here too: `parseTime` must stay `false` and the
collation must be `utf8mb4_bin` (both may simply be omitted — those are the
defaults Noplin applies). A remote target with TLS off prints the same
warning `serve` would. The setup wizard's private-address restriction does
**not** apply to `db copy` — any reachable host works.

A dry run against a populated server looks like:

```sh
noplin db copy --config /etc/noplin/config.toml \
  --to-driver postgres --to-dsn "postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable" \
  --to-password-file /etc/noplin/db_password --dry-run
# -> source: sqlite, schema version 10
# -> target: postgres (postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable), 10 migrations to apply
# -> table                        rows
# -> users                           4
# -> items                        3182
# -> ...
# -> dry run: nothing copied
```

## systemd install: migration runbooks

All runbooks share the same frame — only the provisioning and the
`--to-*` flags change:

1. `sudo systemctl stop noplin`
2. Provision the target database (create DB + user, or pick the SQLite path).
3. Run `noplin db copy` as the `noplin` user.
4. Point the config at the target; handle `bootstrap.json.enc`; flip the
   `[backup]` scheduler if you crossed the SQLite boundary.
5. `sudo -u noplin noplin db status --config /etc/noplin/config.toml` — the
   driver, schema version and row counts must match expectations.
6. `sudo systemctl start noplin`, sync a client, then clean up the old
   database (keep it until you have verified — see [Rolling back](#rolling-back)).

Paths below are the standard install from the README: binary
`/usr/local/bin/noplin`, config `/etc/noplin/config.toml`, data dir
`/var/lib/noplin`, service user `noplin`.

### SQLite → PostgreSQL

```sh
sudo systemctl stop noplin

# 1. Provision the target database and user.
sudo -u postgres createuser --pwprompt noplin     # enter a strong password
sudo -u postgres createdb --owner=noplin noplin

# 2. Store the password where the service (and the copy) can read it.
sudo install -m 0640 -o root -g noplin /dev/null /etc/noplin/db_password
echo 'THE-PASSWORD' | sudo tee /etc/noplin/db_password >/dev/null

# 3. Copy. The source is whatever the config resolves to (the SQLite file).
sudo -u noplin noplin db copy --config /etc/noplin/config.toml \
  --to-driver postgres \
  --to-dsn "postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable" \
  --to-password-file /etc/noplin/db_password
# -> copied users ... / verification table / "copy complete; row counts verified"
```

Then edit `/etc/noplin/config.toml`:

```toml
[db]
driver        = "postgres"
dsn           = "postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable"
password_file = "/etc/noplin/db_password"

[backup]
enabled = false        # the built-in scheduler is SQLite-only; use pg_dump
```

If `/var/lib/noplin/bootstrap.json.enc` exists, delete it or re-run the copy
with `--update-bootstrap` (the command prints a warning when this applies).
Verify and start:

```sh
sudo -u noplin noplin db status --config /etc/noplin/config.toml
# -> driver: postgres, schema version 10, row counts as before
sudo systemctl start noplin
```

After a client has synced cleanly, archive the old SQLite files:

```sh
sudo mkdir -p /var/lib/noplin/old-sqlite
sudo mv /var/lib/noplin/noplin.sqlite* /var/lib/noplin/old-sqlite/
```

(`sslmode=disable` is fine on localhost; for a Postgres on another host use
`sslmode=verify-full` — Noplin warns at startup about unencrypted transport
to non-loopback addresses.)

### SQLite → MySQL/MariaDB

Identical frame; only provisioning and the DSN differ. The database **must**
be `utf8mb4` / `utf8mb4_bin` — Noplin refuses case-insensitive collations
because item ids are case-sensitive.

```sh
sudo systemctl stop noplin

sudo mysql <<'SQL'
CREATE DATABASE noplin CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
CREATE USER 'noplin'@'localhost' IDENTIFIED BY 'THE-PASSWORD';
GRANT ALL PRIVILEGES ON noplin.* TO 'noplin'@'localhost';
SQL

sudo install -m 0640 -o root -g noplin /dev/null /etc/noplin/db_password
echo 'THE-PASSWORD' | sudo tee /etc/noplin/db_password >/dev/null

sudo -u noplin noplin db copy --config /etc/noplin/config.toml \
  --to-driver mysql \
  --to-dsn "noplin@tcp(127.0.0.1:3306)/noplin?parseTime=false&collation=utf8mb4_bin" \
  --to-password-file /etc/noplin/db_password
```

Config afterwards:

```toml
[db]
driver        = "mysql"
dsn           = "noplin@tcp(127.0.0.1:3306)/noplin?parseTime=false&collation=utf8mb4_bin"
password_file = "/etc/noplin/db_password"

[backup]
enabled = false        # use mariadb-dump / mysqldump instead
```

Then the same bootstrap check, `db status`, start, and SQLite archive steps
as the PostgreSQL runbook above.

### PostgreSQL → SQLite

The server only ever opens `<data_dir>/noplin.sqlite`, so copy straight to
that path:

```sh
sudo systemctl stop noplin

sudo -u noplin noplin db copy --config /etc/noplin/config.toml \
  --to-driver sqlite \
  --to-dsn /var/lib/noplin/noplin.sqlite
```

(If an old `noplin.sqlite` from before the original switch is still there,
the copy refuses; add `--force` to overwrite it — it will be wiped.)

Config afterwards:

```toml
[db]
driver = "sqlite"      # dsn/password_file are ignored; remove them

[backup]
enabled = true         # the built-in scheduler works again
```

Handle `bootstrap.json.enc` (delete, or `--update-bootstrap` on the copy),
then `db status` (driver must say `sqlite`), start, verify a client sync,
and finally drop the old database:

```sh
sudo -u postgres dropdb noplin
sudo -u postgres dropuser noplin
```

### MySQL/MariaDB → SQLite

Same as [PostgreSQL → SQLite](#postgresql--sqlite) — the copy command is
byte-for-byte identical (the source comes from the config), and only the
final cleanup differs:

```sh
sudo systemctl stop noplin
sudo -u noplin noplin db copy --config /etc/noplin/config.toml \
  --to-driver sqlite --to-dsn /var/lib/noplin/noplin.sqlite
# ... config to driver = "sqlite", re-enable [backup], bootstrap check,
#     db status, start, verify ...
sudo mysql -e "DROP DATABASE noplin; DROP USER 'noplin'@'localhost';"
```

### PostgreSQL → MySQL/MariaDB

Provision MySQL as in [SQLite → MySQL/MariaDB](#sqlite--mysqlmariadb), then:

```sh
sudo systemctl stop noplin

sudo -u noplin noplin db copy --config /etc/noplin/config.toml \
  --to-driver mysql \
  --to-dsn "noplin@tcp(127.0.0.1:3306)/noplin?parseTime=false&collation=utf8mb4_bin" \
  --to-password-file /etc/noplin/db_password
```

Both engines read a password from `/etc/noplin/db_password` here — if the
MySQL password differs from the Postgres one, put the *MySQL* password in a
second file (e.g. `/etc/noplin/db_password.mysql`), pass that to
`--to-password-file`, and swap the files once the config switches over.
Update `[db]` to the mysql driver/DSN, keep `[backup] enabled = false`,
handle the bootstrap file, `db status`, start, verify, then `dropdb` the old
PostgreSQL database.

### MySQL/MariaDB → PostgreSQL

Mirror image — provision PostgreSQL as in
[SQLite → PostgreSQL](#sqlite--postgresql), then:

```sh
sudo systemctl stop noplin

sudo -u noplin noplin db copy --config /etc/noplin/config.toml \
  --to-driver postgres \
  --to-dsn "postgres://noplin@127.0.0.1:5432/noplin?sslmode=disable" \
  --to-password-file /etc/noplin/db_password.postgres
```

Update `[db]`, handle the bootstrap file, `db status`, start, verify, then
`DROP DATABASE` on the MySQL side.

## Docker install: migration runbooks

Three mechanics make the Docker runbooks work; internalize them first (the
compose project layout is the one from [DOCKER.md](DOCKER.md), run from the
`docker/` directory):

- **The `.env` `COMPOSE_FILE` line selects the database variant.**
  `docker-compose.yml` alone = SQLite;
  `docker-compose.yml:docker-compose.postgres.yml` adds a `postgres:16`
  service; `...:docker-compose.mysql.yml` adds `mariadb:11`. Both variants
  name the service `db` (container `noplin-db`), read the password from the
  `secrets/db_password` file, and set `NOPLIN_DB_*` + 
  `NOPLIN_BACKUP_ENABLED=false` on the `noplin` service.
- **CLI commands run inside the image with
  `docker compose run --rm --no-deps noplin <args>`.** The image's
  entrypoint *is* the `noplin` binary, so the args are the subcommand. A
  `run` gets the merged environment, the `/data` volume, the secrets, and
  the compose network — everything the copy needs. There is no `--config`
  in the container; configuration is environment-only.
- **`-e` overrides on `docker compose run` re-point the *source*.** Once
  the new variant is active in `.env`, the merged environment already says
  "the database is postgres/mysql" — which is where the copy must *write*,
  not read. Overriding `NOPLIN_DB_DRIVER`/`NOPLIN_DB_DSN`/
  `NOPLIN_DB_PASSWORD_FILE` on the `run` swings the source back to the old
  backend for that one command. Caveat: if `/data/bootstrap.json.enc`
  exists (the setup wizard was used), it overrides these variables too —
  the runbooks call this out where it matters.

Volume and network names below are prefixed with the compose project name,
which defaults to the directory name (`docker_noplin-pgdata`,
`docker_default`, …). Confirm yours with `docker volume ls` /
`docker network ls` before deleting anything.

### SQLite → PostgreSQL (docker)

```sh
cd docker                       # your compose project directory
docker compose stop noplin

# 1. Create the DB password secret the postgres variant expects.
mkdir -p secrets
openssl rand -base64 24 | tr -d '\n' > secrets/db_password
chmod 0400 secrets/db_password  # and chown to the host user compose runs as

# 2. Activate the postgres variant: edit .env and uncomment
#    COMPOSE_FILE=docker-compose.yml:docker-compose.postgres.yml

# 3. Start only the database and wait until it is healthy.
docker compose up -d --wait db

# 4. Copy. The -e overrides point the SOURCE at the SQLite file in /data;
#    the target is the new db service over the compose network.
docker compose run --rm --no-deps \
  -e NOPLIN_DB_DRIVER=sqlite -e NOPLIN_DB_DSN= -e NOPLIN_DB_PASSWORD_FILE= \
  noplin db copy \
  --to-driver postgres \
  --to-dsn "postgres://noplin@db:5432/noplin?sslmode=disable" \
  --to-password-file /run/secrets/db_password
# -> per-table progress, verification table, "copy complete"

# 5. If ./data/bootstrap.json.enc exists, remove it (it still points at the
#    old backend and would override the compose environment):
rm -f ./data/bootstrap.json.enc

# 6. Start everything and verify.
docker compose up -d
docker exec noplin noplin db status
# -> driver: postgres, row counts as before
```

After a client syncs cleanly, archive the old SQLite files out of `./data`:

```sh
docker compose stop noplin
mkdir -p old-sqlite && sudo mv data/noplin.sqlite* old-sqlite/
docker compose up -d
```

(`sslmode=disable` is correct here: the connection never leaves the compose
network.)

### SQLite → MySQL/MariaDB (docker)

Same runbook as [SQLite → PostgreSQL (docker)](#sqlite--postgresql-docker)
with two substitutions — `.env` gets
`COMPOSE_FILE=docker-compose.yml:docker-compose.mysql.yml`, and step 4
becomes:

```sh
docker compose run --rm --no-deps \
  -e NOPLIN_DB_DRIVER=sqlite -e NOPLIN_DB_DSN= -e NOPLIN_DB_PASSWORD_FILE= \
  noplin db copy \
  --to-driver mysql \
  --to-dsn "noplin@tcp(db:3306)/noplin?parseTime=false&collation=utf8mb4_bin" \
  --to-password-file /run/secrets/db_password
```

The MariaDB image initializes the database with the right charset/collation
from the compose file; the first `--wait` can take a minute on first boot
while it initializes the volume.

### PostgreSQL → SQLite (docker)

The active variant's environment already points at the *source*, so no `-e`
overrides — and if the wizard wrote `/data/bootstrap.json.enc`, leave it in
place for the copy (it *is* the source config) and remove it after.

```sh
cd docker
docker compose stop noplin

# Copy out of postgres into the SQLite path the server uses.
docker compose run --rm noplin db copy \
  --to-driver sqlite --to-dsn /data/noplin.sqlite
# (add --force if a stale data/noplin.sqlite from pre-postgres days exists)

docker compose down                      # stops the db container too
rm -f ./data/bootstrap.json.enc          # if present — see Before you start

# Re-activate the SQLite-only stack: edit .env back to
#    COMPOSE_FILE=docker-compose.yml    (or just comment the postgres line)
docker compose up -d
docker exec noplin noplin db status      # -> driver: sqlite
```

The base compose file re-enables the built-in backup scheduler
automatically (the `NOPLIN_BACKUP_ENABLED=false` override lived in the
postgres variant). After verification, delete the old database volume:

```sh
docker volume rm docker_noplin-pgdata    # confirm the name with `docker volume ls`
```

### MySQL/MariaDB → SQLite (docker)

Identical to [PostgreSQL → SQLite (docker)](#postgresql--sqlite-docker) —
the copy command does not change at all (the source comes from the
environment); only the final volume cleanup differs:

```sh
docker volume rm docker_noplin-mysqldata
```

### PostgreSQL → MySQL/MariaDB (docker)

Both variants name their service `db`, so they cannot run side by side under
compose. Two options:

**Option A — two hops through SQLite (recommended).** No extra containers;
two lossless copies with an intermediate file that doubles as a backup:

```sh
cd docker
docker compose stop noplin

# Hop 1: postgres -> a scratch SQLite file (NOT /data/noplin.sqlite, to
# avoid colliding with a real pre-existing SQLite database).
docker compose run --rm noplin db copy \
  --to-driver sqlite --to-dsn /data/migrate-scratch.sqlite

docker compose down
# .env: COMPOSE_FILE=docker-compose.yml:docker-compose.mysql.yml
docker compose up -d --wait db

# Hop 2: the scratch file -> mariadb. Overrides point the source at it.
docker compose run --rm --no-deps \
  -e NOPLIN_DB_DRIVER=sqlite -e NOPLIN_DB_DSN= -e NOPLIN_DB_PASSWORD_FILE= \
  noplin db copy \
  --to-driver mysql \
  --to-dsn "noplin@tcp(db:3306)/noplin?parseTime=false&collation=utf8mb4_bin" \
  --to-password-file /run/secrets/db_password

# Hop 1 read /data via the environment; if bootstrap.json.enc exists it
# defined that source — remove it now so it can't override the new backend.
rm -f ./data/bootstrap.json.enc

docker compose up -d
docker exec noplin noplin db status      # -> driver: mysql
rm -f ./data/migrate-scratch.sqlite      # after verification
docker volume rm docker_noplin-pgdata    # after verification
```

**Option B — temporary target container (single direct copy).** Run the new
engine temporarily on the compose network, attached to the volume the new
variant will adopt:

```sh
cd docker
docker compose stop noplin

docker volume create docker_noplin-mysqldata
docker run --rm -d --name noplin-db-new --network docker_default \
  -v docker_noplin-mysqldata:/var/lib/mysql \
  -e MARIADB_DATABASE=noplin -e MARIADB_USER=noplin \
  -e MARIADB_PASSWORD="$(cat secrets/db_password)" \
  -e MARIADB_ROOT_PASSWORD="$(cat secrets/db_password)" \
  mariadb:11
until docker exec noplin-db-new healthcheck.sh --connect >/dev/null 2>&1; do sleep 2; done

# Old variant still active in .env => source env is the old postgres.
docker compose run --rm --no-deps noplin db copy \
  --to-driver mysql \
  --to-dsn "noplin@tcp(noplin-db-new:3306)/noplin?parseTime=false&collation=utf8mb4_bin" \
  --to-password-file /run/secrets/db_password

docker compose down && docker stop noplin-db-new   # the volume persists
# .env: COMPOSE_FILE=docker-compose.yml:docker-compose.mysql.yml
docker compose up -d       # adopts docker_noplin-mysqldata (compose may
                           # warn the volume "exists but was not created by
                           # Docker Compose" — that is expected and fine)
docker exec noplin noplin db status
rm -f ./data/bootstrap.json.enc          # if present
docker volume rm docker_noplin-pgdata    # after verification
```

### MySQL/MariaDB → PostgreSQL (docker)

The mirror of the previous section. Option A hops via
`/data/migrate-scratch.sqlite` exactly as above with the drivers swapped
(`--to-driver postgres --to-dsn "postgres://noplin@db:5432/noplin?sslmode=disable"`
in hop 2, `.env` switched to the postgres variant). Option B's temporary
container becomes:

```sh
docker volume create docker_noplin-pgdata
docker run --rm -d --name noplin-db-new --network docker_default \
  -v docker_noplin-pgdata:/var/lib/postgresql/data \
  -e POSTGRES_DB=noplin -e POSTGRES_USER=noplin \
  -e POSTGRES_PASSWORD="$(cat secrets/db_password)" \
  postgres:16
until docker exec noplin-db-new pg_isready -U noplin >/dev/null 2>&1; do sleep 2; done

docker compose run --rm --no-deps noplin db copy \
  --to-driver postgres \
  --to-dsn "postgres://noplin@noplin-db-new:5432/noplin?sslmode=disable" \
  --to-password-file /run/secrets/db_password
```

…then `down`, stop the temp container, switch `.env` to the postgres
variant, `up -d`, verify, and remove `docker_noplin-mysqldata`.

## Verifying the migration

`db copy` already verified row counts and two integrity checks before it
reported success. Before deleting anything, additionally confirm:

1. **`noplin db status`** against the *new* config shows the new driver, the
   same schema version, and the same row counts the copy printed.
2. **Web UI**: log in (a 2FA-enabled account proves `secret.key` survived),
   open a note, check an uploaded attachment renders, open
   `/admin/database` (no pending migrations) and `/admin/audit` (history
   intact).
3. **A real client sync**: an already-configured Joplin client must sync
   *incrementally* — a spontaneous full re-download means the change-log
   cursors did not survive, i.e. you are not actually pointed at the copied
   database (check the bootstrap file, point 3 of
   [Before you start](#before-you-start)).
4. **Published links** still resolve, and a share recipient still sees the
   shared folder.

## Fallback: per-user JEX export/import

`noplin export` / `noplin import` move a *user's notes* as a standard Joplin
JEX archive. It works between any pair of backends (export from the old
server, import into a freshly initialized one) and is the right tool when
you want to migrate only some accounts or deliberately start fresh.

**Default import mode is `additive`:** item ids are **remapped**, so:

- every client must be re-pointed and will do a **full re-sync**;
- sessions, folder shares, publish links, 2FA enrollment + recovery codes,
  admin/runtime settings, branding, quotas, and the audit log are **not**
  carried over;
- accounts themselves must be re-created first (`noplin user add`), with new
  passwords.

To restore into an existing account while keeping archive ids (closer to a
true restore for clients that already know those ids), use
`--mode overwrite --confirm <email>` after the account exists: that wipes the
user's owned items and shares first, then imports with preserved ids. Other
modes (`merge-newest`, `backup-wins`, `local-wins`) merge into existing data
without a full wipe — see [README — Web JEX import/export](README.md#web-jex-importexport).

systemd shape (per user):

```sh
sudo -u noplin noplin export --config /etc/noplin/config.toml \
  --email alice@example.com --file /tmp/alice.jex

# point config at the NEW backend, then:
sudo -u noplin noplin db init --config /etc/noplin/config.toml
NOPLIN_PASSWORD='temp-password' sudo -E -u noplin noplin user add \
  --config /etc/noplin/config.toml --email alice@example.com
sudo -u noplin noplin import --config /etc/noplin/config.toml \
  --email alice@example.com --file /tmp/alice.jex
# or id-preserving restore into an existing account:
# sudo -u noplin noplin import --config /etc/noplin/config.toml \
#   --email alice@example.com --mode overwrite --confirm alice@example.com \
#   --file /tmp/alice.jex
```

Docker shape (stream through stdio; the distroless image has no shell):

```sh
docker exec noplin noplin export --email alice@example.com --file - > alice.jex
# ... switch the compose variant, docker compose up -d ...
docker exec -e NOPLIN_PASSWORD='temp-password' noplin \
  noplin user add --email alice@example.com
docker exec -i noplin noplin import --email alice@example.com --file - < alice.jex
```

Loop over `noplin user list` to do every account.

## Rolling back

`db copy` never writes to the source, so rollback is pure configuration:

1. Stop the server.
2. Revert `[db]` in `config.toml` (systemd) or the `COMPOSE_FILE` line in
   `.env` (Docker) to the old backend.
3. If you used `--update-bootstrap` or deleted `bootstrap.json.enc`, restore
   the old state (re-running the copy back the other way with
   `--update-bootstrap`, or simply deleting the file so plain config wins).
4. Start and run `noplin db status` — it must show the old driver again.

This is why every runbook defers destroying the old database (file, volume,
`DROP DATABASE`) until after a verified client sync. Note that writes made
*after* the switch exist only in the new backend; rolling back abandons
them — to keep them, run `db copy` in the reverse direction instead (with
`--force`, since the old database is non-empty).

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `copy: target table users is not empty (N rows); use --force to overwrite` | The target holds data (e.g. a previous attempt, or an old database from before an earlier switch). `--force` wipes the target's tables and copies fresh. |
| `copy: schema version mismatch (source X, target Y)` | The binary running the copy is older than the one that last migrated the source. Use the current binary (it migrates the target itself; `noplin migrate` brings the source up to date if needed). |
| `db: mysql dsn: parseTime must be false/collation must be utf8mb4_bin` | The MySQL DSN overrides Noplin's mandatory settings. Drop those parameters or set them exactly as required: `parseTime=false&collation=utf8mb4_bin`. |
| `db status` still shows the **old** driver after switching the config | `bootstrap.json.enc` is overriding your config — point 3 of [Before you start](#before-you-start). Delete it or re-run the copy with `--update-bootstrap`. |
| Clients do a full re-sync after migrating with `db copy` | Same cause as above in almost every case: the server opened a *different* (fresh) database, not your copy target. `db copy` preserves sync cursors — a full re-sync means the server is not reading the copied data. |
| `warning: ... unencrypted transport ...` during the copy | The target DSN points at a non-loopback host with TLS off. Fine inside a compose network; for a real remote server use `sslmode=verify-full` (Postgres) or TLS (MySQL). |
| Docker: `docker volume rm` says the volume is in use / wrong name | The volume prefix is the compose project name (usually the directory name). `docker volume ls` to find it; `docker compose down` first so no container holds it. |
| Docker: the copy cannot reach the target container | `docker compose run` joins the project's default network — the target must be on it too (Option B uses `--network docker_default` for exactly this reason; adjust the prefix to your project name). |
| The copy is refused with `target is the source database` | The `--to-dsn` resolves to the database the config already points at. Copy to a different file/DSN, or re-check which backend the config (or bootstrap file) actually selects with `noplin db status`. |
