# Noplin Server — Docker install

This is the complete guide for running Noplin as a container. It is orthogonal
to the bare-metal systemd install in [`deploy/`](deploy) and the
[README](README.md#build--install): both put the same Go binary behind the same
nginx reverse proxy on the same loopback port (`127.0.0.1:22300`), so the
example [`deploy/nginx-noplin.conf`](deploy/nginx-noplin.conf) works
**unchanged** — it already terminates TLS and proxies to that port. What differs
is only how the process itself is packaged and supervised: a hardened container
under `docker compose` instead of a hardened systemd unit.

The images ship no shell or package manager by default (distroless), run as an
unprivileged user, and carry a built-in healthcheck. Configuration is entirely
by environment variable — every `config.toml` key has a `NOPLIN_<...>` override
(see [Configuration](README.md#configuration)), and the image sets the two that
must differ inside a container: `NOPLIN_LISTEN=0.0.0.0:22300` (so the mapped
port is reachable) and `NOPLIN_DATA_DIR=/data` (the mount point).

**All compose commands below are run from the `docker/` directory** (that is
where the compose files and your `.env` live). File paths shown as `data/`,
`backups/`, `secrets/`, `dist/` are therefore relative to `docker/`.

## Contents

- [Overview & variants](#overview--variants)
- [Building the images](#building-the-images)
- [Transferring to a server](#transferring-to-a-server)
- [First run](#first-run)
- [The reverse proxy: nginx + Let's Encrypt](#the-reverse-proxy-nginx--lets-encrypt)
- [Creating users](#creating-users)
- [Data layout & backup mounts](#data-layout--backup-mounts)
- [Backup & restore (all three databases)](#backup--restore-all-three-databases)
- [External databases & the password secret](#external-databases--the-password-secret)
- [Migrating from the systemd install](#migrating-from-the-systemd-install)
- [Upgrades & rollback](#upgrades--rollback)
- [Metrics](#metrics)
- [Hardening notes](#hardening-notes)
- [Local testing without HTTPS](#local-testing-without-https)
- [Troubleshooting](#troubleshooting)

## Overview & variants

Two image variants are built from the same
[`docker/Dockerfile`](docker/Dockerfile), selected with `--target`. Both run
identically — same entrypoint, same environment, same healthcheck helper, same
non-root uid `65532`, and both ship CA certificates and zoneinfo (so `TZ`
works). They differ only in the base layer:

| | **distroless** (default) | **alpine** |
| --- | --- | --- |
| Base | `gcr.io/distroless/static` | `alpine:3.22` |
| Tags | `noplin:<ver>`, `noplin:latest` | `noplin:<ver>-alpine`, `noplin:latest-alpine` |
| Image size | ~30.5 MB | ~37.1 MB |
| Shell | **none** — `docker exec noplin sh` fails with `executable file not found` | busybox — `docker exec -it noplin sh` works for debugging |
| Package manager | none | `apk` present (larger audit surface) |
| Attack surface | smallest (essentially no userland) | slightly larger |
| Use when | you want the smallest, hardest image (recommended) | you want an in-container shell to poke around |

Choose **distroless** unless you specifically want a shell inside the container.
Management commands (`noplin user add`, `backup`, etc.) work in **both**
variants — the entrypoint execs the binary directly, so no shell is needed even
on distroless (see [Creating users](#creating-users)).

The `NOPLIN_IMAGE` variable in `.env` selects which tag compose runs; it
defaults to `noplin:latest` (distroless). Set it to `noplin:latest-alpine` for
the alpine variant.

### Database variants

By default Noplin uses SQLite (single file, zero setup). Two compose override
files add an external database instead, activated by a single `COMPOSE_FILE`
line in `.env`:

| Variant | Override file | DB image | Activate with |
| --- | --- | --- | --- |
| SQLite (default) | *(none)* | — | nothing to set |
| PostgreSQL | [`docker/docker-compose.postgres.yml`](docker/docker-compose.postgres.yml) | `postgres:16` | `COMPOSE_FILE=docker-compose.yml:docker-compose.postgres.yml` |
| MySQL/MariaDB | [`docker/docker-compose.mysql.yml`](docker/docker-compose.mysql.yml) | `mariadb:11` | `COMPOSE_FILE=docker-compose.yml:docker-compose.mysql.yml` |

Both external-database variants ship their credentials through a single Docker
secret file rather than an env var — see
[External databases & the password secret](#external-databases--the-password-secret).

Already running on one backend and want another? `noplin db copy` migrates
all data (including client sync cursors) between any two of the three — see
[dbmigration.md](dbmigration.md) for Docker-specific runbooks covering every
direction.

## Building the images

Build from a checkout on any machine with Docker (with buildx). From the repo
root:

```sh
make docker-release      # or: ./docker/build.sh
```

This builds the full matrix — both variants for both architectures — and writes
four gzipped `docker load` tarballs to `docker/dist/`:

```
docker/dist/noplin-<ver>-distroless-amd64.tar.gz    (~11–14 MB each)
docker/dist/noplin-<ver>-distroless-arm64.tar.gz
docker/dist/noplin-<ver>-alpine-amd64.tar.gz
docker/dist/noplin-<ver>-alpine-arm64.tar.gz
```

The native-architecture images are also loaded into the local Docker daemon, so
`docker compose up` works immediately on the build host.

**Cross-compilation needs no QEMU.** The compile stage runs on the build host's
architecture and Go cross-compiles the binary; the final image stages contain
no `RUN` steps (`CGO_ENABLED=0`, pure-Go SQLite driver). Building the arm64
image on an amd64 host — or vice versa — Just Works.

Build knobs (environment variables):

```sh
# Only what you need — e.g. just the distroless amd64 image:
VARIANTS=distroless ARCHES=amd64 ./docker/build.sh

# Pin the version stamp explicitly (overrides the git-derived one):
VERSION=1.2.3 ./docker/build.sh
```

- `VARIANTS` — space-separated: `distroless`, `alpine` (default: both).
- `ARCHES` — space-separated: `amd64`, `arm64` (default: both).
- `VERSION` — the version stamped into the binary and the tags.

**Version stamping.** With `VERSION` unset the build derives it from
`git describe --tags --always --dirty`. With the `v1.0.2` tag present, that
yields `v1.0.2` on the tagged commit, or `v1.0.2-<n>-g<hash>` for later
commits. A tagless bare-hash checkout is normalized to `v1.0.2-g<hash>[-dirty]`,
and if git is unavailable the build falls back to `v1.0.2`.

### One critical warning about tags

**Every architecture's tarball carries the *same* tags** (`noplin:<ver>`,
`noplin:latest`, and the `-alpine` pair). On the target server, load **only**
the tarball matching that server's architecture. Loading a second architecture
would overwrite the tags with an image the machine cannot execute, and the
container would fail with an **exec format error**.

Check the target's architecture with `uname -m` and pick the matching tarball:

| `uname -m` | tarball arch |
| --- | --- |
| `x86_64` | `amd64` |
| `aarch64` | `arm64` |

After loading, verify the image really is the right architecture:

```sh
docker image inspect --format '{{.Architecture}}' noplin:latest
# -> amd64   (must match the server)
```

## Transferring to a server

Copy one tarball (the matching variant and architecture) to the server and load
it into Docker:

```sh
# On the build host — copy the distroless amd64 image over:
scp docker/dist/noplin-<ver>-distroless-amd64.tar.gz server:

# On the server — load it into the local Docker daemon:
docker load -i noplin-<ver>-distroless-amd64.tar.gz
```

You also need the compose files on the server. Copy the whole `docker/`
directory (or at least `docker-compose.yml`, the override file for your database
variant, and `.env.example`) alongside the tarball — the commands below all run
from that `docker/` directory.

## First run

All commands run from the `docker/` directory.

```sh
# 1. Create your environment file and edit it.
cp .env.example .env
$EDITOR .env
```

At minimum set **`NOPLIN_BASE_URL`** to the public HTTPS URL your reverse proxy
serves (e.g. `https://notes.example.com`). This is not optional — it must match
what browsers and clients actually use, because the web UI's cookies and
CSRF/same-origin checks compare against it. A mismatch breaks browser logins
(see [Troubleshooting](#troubleshooting)). Compose refuses to start if
`NOPLIN_BASE_URL` is unset.

```sh
# 2. Create the data and backup directories and give them to the container's user.
mkdir -p data backups
sudo chown 65532:65532 data backups
```

The container runs as uid:gid `65532:65532` ("nonroot") and must be able to
write `/data` and `/backups`. Either `chown` those directories to `65532` as
above, or — to reuse an existing host user that already owns them — set
`NOPLIN_RUN_AS` in `.env` to that user's `uid:gid` (e.g.
`NOPLIN_RUN_AS=1000:1000`).

```sh
# 3. Start it.
docker compose up -d
```

The container publishes on `127.0.0.1:22300` by default (`NOPLIN_BIND` in
`.env`). Point the nginx vhost at it — no config change needed, since
[`deploy/nginx-noplin.conf`](deploy/nginx-noplin.conf) already proxies to
`127.0.0.1:22300` and terminates TLS. Set that vhost up next, in
[The reverse proxy](#the-reverse-proxy-nginx--lets-encrypt).

### Verifying it's up

The image has a built-in [`HEALTHCHECK`](docker/healthcheck/main.go) — a tiny Go
helper that probes `/api/ping` (it exists because distroless has no shell or
`curl`). Docker runs it automatically:

```sh
docker inspect --format '{{.State.Health.Status}}' noplin
# -> healthy

# Or hit the endpoint directly through the mapped port:
curl http://127.0.0.1:22300/api/ping
# -> {"status":"ok",...}
```

If it never reaches `healthy`, check `docker logs noplin`.

## The reverse proxy: nginx + Let's Encrypt

The container binds `127.0.0.1:22300` and speaks plain HTTP; TLS termination is
the host's job. This section walks a fresh Ubuntu/Debian server from nothing to
a working HTTPS front end using nginx and a Let's Encrypt certificate. If you
already run nginx for a systemd install, you are done — the same vhost proxies
the container unchanged; skip to [Creating users](#creating-users).

### 1. Install nginx and open the firewall

```sh
sudo apt install nginx
sudo ufw allow 'Nginx Full'      # opens 80 and 443
```

Note that port **22300 is never opened to the outside** — the compose port
binding is `127.0.0.1:22300`, so the container is reachable only from the host
itself. nginx (on the same host) reaches it over loopback; the public internet
reaches only 80/443. There is nothing to firewall on 22300 because it was never
published beyond loopback in the first place.

### 2. Install the vhost

The example [`deploy/nginx-noplin.conf`](deploy/nginx-noplin.conf) is the whole
config, reproduced and explained below. Install it the usual Debian/Ubuntu way:

```sh
sudo cp deploy/nginx-noplin.conf /etc/nginx/sites-available/noplin
sudo ln -s /etc/nginx/sites-available/noplin /etc/nginx/sites-enabled/noplin
# edit server_name + ssl_certificate paths in the copied file
sudo nginx -t && sudo systemctl reload nginx
```

Here is the file in full:

```nginx
# Redirect all plain HTTP to HTTPS.
server {
    listen 80;
    listen [::]:80;
    server_name notes.example.com;

    return 301 https://$host$request_uri;
}

server {
    listen 443 ssl;
    listen [::]:443 ssl;
    http2 on;
    server_name notes.example.com;

    # TLS certificate (replace with your real paths, e.g. from certbot/Let's Encrypt).
    ssl_certificate     /etc/letsencrypt/live/notes.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/notes.example.com/privkey.pem;

    ssl_protocols       TLSv1.2 TLSv1.3;
    ssl_prefer_server_ciphers off;

    #   add_header Strict-Transport-Security "max-age=63072000; includeSubDomains" always;

    client_max_body_size 300M;

    location / {
        proxy_pass http://127.0.0.1:22300;

        proxy_set_header Host              $host;
        proxy_set_header X-Real-IP         $remote_addr;
        proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # Syncing large batches can take a while; give it room.
        proxy_read_timeout 120s;
    }
}
```

Block by block:

- **The port-80 server** listens on IPv4 and IPv6 and does exactly one thing:
  `return 301 https://$host$request_uri` — a permanent redirect of every plain
  HTTP request to the same path over HTTPS. (During the very first certificate
  issuance certbot temporarily inserts an ACME challenge `location` here; see
  [step 3](#3-obtain-the-certificate-with-certbot).)
- **The TLS server** listens on 443 with `http2 on`. `ssl_certificate` /
  `ssl_certificate_key` point at the Let's Encrypt files certbot will create in
  step 3 (edit `notes.example.com` to your host). `ssl_protocols TLSv1.2
  TLSv1.3` disables everything older.
- **HSTS** is left commented. Noplin itself does not emit HSTS (it lives behind
  this proxy), so set it here at the TLS edge once you are confident TLS is
  permanently in place — start with a short `max-age` while testing, and only
  add `includeSubDomains`/`preload` if *every* subdomain is HTTPS.
- **`proxy_pass http://127.0.0.1:22300`** forwards to the container's loopback
  binding. Everything under `location /` is proxied, so the sync API, the web
  UI, and static assets all flow through here.
- **The four `proxy_set_header` lines**, and why each matters:
  - `Host $host` — passes the browser's Host through unchanged. Noplin compares
    it against `base_url` for the web UI's cookie scope and CSRF/same-origin
    checks; if nginx rewrote it, browser logins would break.
  - `X-Real-IP $remote_addr` and `X-Forwarded-For $proxy_add_x_forwarded_for` —
    carry the real client IP. **Noplin ignores these unless the direct peer is a
    configured trusted proxy**, so set `security.trusted_proxies` (e.g.
    `["127.0.0.1/32"]`) or `security.trusted_proxy_count` in the config
    ([Configuration](README.md#configuration)) so login rate-limiting and the
    audit log record the real client IP rather than nginx's `127.0.0.1`.
  - `X-Forwarded-Proto $scheme` — tells Noplin the original request was HTTPS
    even though the hop to the container is plain HTTP, so scheme-dependent
    logic and generated links stay `https://`.
- **`client_max_body_size 300M`** — this is the nginx cap on request body size,
  and it must sit *at or above* Noplin's own `max_request_size` (default
  **250 MiB**), or large sync batches and JEX imports would be rejected at the
  proxy with a `413` before ever reaching the app. `300M` leaves headroom above
  the 250 MiB default. Noplin's smaller per-route caps
  (`security.max_web_request_size`, `jex.max_import_bytes`) bind first, so only
  raise this further if you also raise one of those.
- **`proxy_read_timeout 120s`** — a large sync batch can take a while to
  process; the default 60s can cut long uploads short, so this gives them room.

Note that `/metrics` is deliberately **not** proxied here — see
[Metrics](#metrics).

### 3. Obtain the certificate with certbot

Install certbot from snap (the recommended channel on Ubuntu):

```sh
sudo snap install --classic certbot
sudo ln -s /snap/bin/certbot /usr/local/bin/certbot   # if not already on PATH
```

There are two ways to get the first certificate, and the ordering matters
because the vhost above references cert files that do not exist yet:

- **Easiest — let the nginx plugin handle it.** Point DNS for
  `notes.example.com` at the server first, then run:

  ```sh
  sudo certbot --nginx -d notes.example.com
  ```

  certbot proves control of the domain over HTTP on port 80, obtains the cert,
  and edits the vhost's `ssl_certificate*` lines to the real paths for you. If
  your vhost still has the placeholder cert paths (so `nginx -t` fails and nginx
  will not start), install the config with the port-80 server only — comment out
  the 443 server block, reload, run the command above, then re-enable 443; or
  use the webroot flow below which does not need nginx to already be serving
  TLS.

- **Webroot flow** (useful when you install the full vhost first). Add an ACME
  location to the port-80 server, reload nginx, then issue against that webroot:

  ```nginx
  # inside the `listen 80` server, before the 301:
  location /.well-known/acme-challenge/ { root /var/www/certbot; }
  ```

  ```sh
  sudo mkdir -p /var/www/certbot
  sudo certbot certonly --webroot -w /var/www/certbot -d notes.example.com
  sudo systemctl reload nginx
  ```

Either way you end up with `/etc/letsencrypt/live/notes.example.com/fullchain.pem`
and `privkey.pem`, which the vhost already points at.

### 4. Confirm auto-renewal

The snap installs a systemd timer that renews certificates automatically. Verify
it and dry-run a renewal:

```sh
systemctl list-timers snap.certbot.renew.timer
sudo certbot renew --dry-run
```

### 5. Verify end-to-end

```sh
# HTTP is redirected to HTTPS:
curl -I http://notes.example.com
# -> HTTP/1.1 301 Moved Permanently   (Location: https://notes.example.com/)

# HTTPS reaches the app:
curl https://notes.example.com/api/ping
# -> {"status":"ok",...}
```

Then open `https://notes.example.com/` in a browser and log in (after
[creating a user](#creating-users)).

## Creating users

With the shipped compose files the server starts straight into normal serving
(the first-run web wizard only appears for an external database with no DSN
configured, which the Postgres/MySQL overrides never leave unset), so create the
initial admin from the CLI, exactly as on bare metal but through `docker exec`.
The image's entrypoint execs the `noplin` binary directly (it's on `PATH` at
`/usr/local/bin`), so this works on **both** variants, including shell-less
distroless. Pass the password via the environment so it stays out of the process
list:

```sh
docker exec -e NOPLIN_PASSWORD='choose-a-strong-password' \
  noplin noplin user add --email you@example.com --admin
```

You can now log in to the web UI at your `NOPLIN_BASE_URL` and point Joplin
clients at the same URL.

Note the doubled `noplin`: the first is the **container name**, the second is
the **binary** (the entrypoint). No `--config` flag is needed — the image runs
with the environment-based config and `NOPLIN_DATA_DIR=/data`.

Every other subcommand works the same way:

```sh
docker exec noplin noplin user list
docker exec noplin noplin user disable --email alice@example.com
docker exec noplin noplin user enable  --email alice@example.com
docker exec -e NOPLIN_PASSWORD='new-secret' \
  noplin noplin user reset-password --email alice@example.com
docker exec noplin noplin backup
docker exec noplin noplin db status
docker exec noplin noplin version
docker exec noplin noplin export --email alice@example.com --file - > alice.jex
# Wipe all owned notes/shares (typed confirm = email); account row kept:
docker exec noplin noplin user wipe-data --email alice@example.com --confirm alice@example.com
# Restore with id-preserving overwrite (wipes first):
docker exec -i noplin noplin import --email alice@example.com --mode overwrite \
  --confirm alice@example.com --file - < alice.jex
# Merge modes: --mode merge-newest|backup-wins|local-wins (no wipe).
```

On the external-database variants these CLI commands read the DB password from
the same secret file the server uses (`NOPLIN_DB_PASSWORD_FILE` is set in the
override), so `db status`, `user add`, `backup` and the rest connect without any
extra flags. See the [README usage section](README.md#usage) for the full
command set. Import modes and the web UI wipe/restore flow are documented in
[README — Web JEX import/export](README.md#web-jex-importexport).

## Data layout & backup mounts

The compose file mounts two host directories into the container:

- **`./data → /data`** (set by `NOPLIN_DATA`) holds the persistent state:
  - `noplin.sqlite` (plus its `-wal` / `-shm` sidecars) — the entire database
    (SQLite mode). With an external database this file is absent and `/data`
    holds only `secret.key`.
  - `secret.key` — the auto-generated server key. **Back it up.** It encrypts
    stored TOTP (2FA) secrets and the setup-wizard bootstrap file; losing it
    makes existing 2FA enrollments undecryptable. It is generated on first run
    if absent (or set `NOPLIN_SECRET_KEY` explicitly instead).
- **`./backups → /backups`** (set by `NOPLIN_BACKUPS`, paired with
  `NOPLIN_BACKUP_DIR=/backups` in the compose file) — a **dedicated** mount for
  the built-in scheduler's snapshots, so they can be synced or rotated
  independently of the live database. Snapshots land in the host's
  `docker/backups/` directory.

Because both are host bind mounts, everything is visible and backup-able
directly from the host filesystem under `docker/data/` and `docker/backups/`.

A snapshot taken with `docker exec noplin noplin backup` appears on the host as,
for example, `docker/backups/noplin-20260726-031337.sqlite.gz`, owned by uid
`65532`, mode `0600`. The filename pattern is
`noplin-<YYYYMMDD-HHMMSS>.sqlite[.gz]` (timestamp in UTC).

The admin audit page's **Trim log** archives land in the same mount:
`<UTC yyyymmdd-hhmm>.auditlog` files (JSON Lines, mode `0600`), visible on
the host under `docker/backups/`. Snapshot retention never prunes them —
rotate or remove them from the host yourself.

**Reverting to the old single-directory layout.** To put backups back inside the
data directory (`<data>/backups`, the pre-dedicated-mount behaviour), delete
both the `./backups:/backups` mount **and** the `NOPLIN_BACKUP_DIR: /backups`
environment line in [`docker/docker-compose.yml`](docker/docker-compose.yml).

**Named-volume alternative.** To use a Docker-managed volume instead of a host
bind mount, uncomment the two marked blocks in
[`docker/docker-compose.yml`](docker/docker-compose.yml) — the
`- noplin-data:/data` line under the service's `volumes:` and the top-level
`volumes:` block declaring `noplin-data`. A matching `noplin-backups` volume can
be set up the same way for the `/backups` mount.

## Backup & restore (all three databases)

The built-in backup scheduler is **SQLite-only** — it uses `VACUUM INTO`, which
is SQLite-specific. On the Postgres and MySQL variants it is explicitly disabled
in the override (`NOPLIN_BACKUP_ENABLED=false`); use the database server's own
dump tooling instead. Each database's runbook follows.

### SQLite

The scheduler runs **inside** the container (default: every 24h, retain 14,
gzip) and writes to `/backups`, visible on the host at `docker/backups/`. Tune
it with the `NOPLIN_BACKUP_*` environment variables (see the
[config reference](README.md#configuration)) for a different interval or
retention — or edit the schedule at runtime from `/admin/backup` (interval,
anchor time-of-day, enable/disable): the env values are only the defaults
until an admin saves a schedule, which is then stored in the database and
survives container restarts (see [Backups](README.md#backups)).

```sh
# Take a snapshot right now:
docker exec noplin noplin backup
```

**Restore** is the same shape as bare metal — swap the database file while the
server is stopped:

```sh
# 1. Stop the container so nothing is writing.
docker compose stop noplin

# 2. Decompress the snapshot if it's gzipped (files are under ./backups).
gunzip -k backups/noplin-<timestamp>.sqlite.gz

# 3. Replace the live database. Remove stale -wal/-shm sidecars first.
rm -f data/noplin.sqlite-wal data/noplin.sqlite-shm
cp backups/noplin-<timestamp>.sqlite data/noplin.sqlite
sudo chown 65532:65532 data/noplin.sqlite

# 4. Start again.
docker compose up -d
```

### PostgreSQL

The scheduler is disabled in the override. Dump the database from the `noplin-db`
container with `pg_dump`:

```sh
docker exec noplin-db pg_dump -U noplin noplin > backup.sql
```

To **restore**, stop noplin so nothing writes, then load the dump into a fresh
database with `psql` (or `pg_restore` for a custom-format dump):

```sh
docker compose stop noplin
# recreate / empty the target database as needed, then:
docker exec -i noplin-db psql -U noplin noplin < backup.sql
docker compose up -d
```

### MySQL/MariaDB

The scheduler is disabled in the override. The root credentials are the *same*
secret as the app user (the override sets `MARIADB_ROOT_PASSWORD_FILE` to the
same file), so `mariadb-dump` can read the password straight from
`/run/secrets/db_password` inside the container:

```sh
docker exec noplin-db sh -c 'mariadb-dump --password="$(cat /run/secrets/db_password)" noplin' > backup.sql
```

To **restore**, stop noplin and feed the dump back through the `mariadb` client
the same way:

```sh
docker compose stop noplin
docker exec -i noplin-db sh -c 'mariadb --password="$(cat /run/secrets/db_password)" noplin' < backup.sql
docker compose up -d
```

## External databases & the password secret

Both external-database variants (`postgres` and `mysql`) carry the database
password in a single **Docker secret file** rather than an environment variable.
This is Noplin's `db.password_file` feature:
`NOPLIN_DB_PASSWORD_FILE=/run/secrets/db_password` makes Noplin read the password
from that file (trailing newlines trimmed) and inject it into a *password-less*
`NOPLIN_DB_DSN` at open time using the DB driver's own DSN machinery. That means
**any password characters work with no URL-encoding or escaping** — the DSN
itself never carries the secret. It applies uniformly to `serve`, to **every**
CLI subcommand (`db status`, `user add`, `backup`, ...), and to the setup wizard.

(A literal `NOPLIN_DB_PASSWORD` env var also exists; it is mutually exclusive
with the file form. Both are rejected for the sqlite driver. See
[Passing the password separately](README.md#passing-the-password-separately) for
the full mechanism.)

### How the secret is wired

One host file — `docker/secrets/db_password` — is consumed by **both**
containers:

- the **database** container reads it as `POSTGRES_PASSWORD_FILE` (postgres) or
  `MARIADB_PASSWORD_FILE` + `MARIADB_ROOT_PASSWORD_FILE` (mariadb), to
  initialize the user;
- **noplin** reads it as `NOPLIN_DB_PASSWORD_FILE` and injects it into the DSN.

The compose override declares it as a top-level
`secrets: { db_password: { file: ./secrets/db_password } }`, which Compose mounts
**read-only** at `/run/secrets/db_password` in each service that lists it.

Create it once before the first `docker compose up`:

```sh
mkdir -p secrets
(umask 077; openssl rand -base64 32 | tr -d '\n' > secrets/db_password)
sudo chown 65532:65532 secrets/db_password
sudo chmod 0400 secrets/db_password
```

**Why owner `65532`, mode `0400` works for every reader.** Compose file-secrets
are read-only bind mounts that **preserve the host file's owner and mode** —
Compose does not apply `mode:`/`uid:` for file secrets (those only apply to swarm
secrets), so whatever the host file is, the container sees. noplin runs as
`65532`, so it needs owner-read (`0400` + owner `65532`). The postgres and
mariadb entrypoints read their `*_PASSWORD_FILE` **as root, before dropping
privileges**, so root's read access covers them regardless. If you customized
`NOPLIN_RUN_AS`, chown the secret to that uid instead.

Verified: with this wiring the password appears **nowhere** in
`docker inspect noplin` env output, and a password containing spaces and `@`
works on both postgres and mysql.

### PostgreSQL

Set in `.env`:

```sh
COMPOSE_FILE=docker-compose.yml:docker-compose.postgres.yml
```

Create the secret file (above), then:

```sh
docker compose up -d
```

This starts `postgres:16` (container `noplin-db`) plus `noplin`. noplin waits for
the database's `pg_isready` healthcheck before starting, then runs its migrations
automatically (16 tables). Postgres data lives in a named volume
(`noplin-pgdata`); the app's `./data` directory then holds only `secret.key`.

The database is reachable only on the private compose network (no published
port), which is why the DSN uses `sslmode=disable`. The DSN in the override is
deliberately password-less:

```
NOPLIN_DB_DSN=postgres://noplin@db:5432/noplin?sslmode=disable
```

— the password is supplied out-of-band from the secret file, as described above.

### MySQL/MariaDB

Set in `.env`:

```sh
COMPOSE_FILE=docker-compose.yml:docker-compose.mysql.yml
```

Create the secret file (above), then `docker compose up -d`. This starts
`mariadb:11` (container `noplin-db`, the same image `make test-mysql` uses) plus
`noplin`. mariadb initializes more slowly than postgres, so its healthcheck
(`healthcheck.sh --connect --innodb_initialized`) is given a longer retry budget
(24 retries); noplin waits for it before applying migrations.

The password-less DSN in the override is:

```
NOPLIN_DB_DSN=noplin@tcp(db:3306)/noplin?parseTime=false&collation=utf8mb4_bin
```

**Those two query parameters are required.** Noplin refuses to start with any
other values (`parseTime=true` breaks its int64 timestamp scans; a non-binary
collation would silently make id/hash comparisons case-insensitive). If you edit
the DSN, keep `parseTime=false&collation=utf8mb4_bin` — see
[DSN formats](README.md#dsn-formats) for the reasoning.

### Rotating the database password

**Important caveat:** the postgres/mariadb images apply their `*_PASSWORD_FILE`
**only at the first initialization of their data volume**. Changing
`secrets/db_password` later does **not** change the password already stored in an
existing database volume. To rotate:

1. Change the password inside the running database (`ALTER USER noplin WITH
   PASSWORD '...'` on postgres; `SET PASSWORD FOR 'noplin'@'%' = ...` on
   mariadb) — or destroy and recreate the DB volume if you don't need the data.
2. Write the new value into `secrets/db_password` (same owner/mode as above).
3. `docker compose restart noplin` — noplin re-reads the file at **every** start,
   so it picks up the new password immediately.

## Migrating from the systemd install

Moving an existing bare-metal (systemd) instance to Docker keeps the same
database, the same `secret.key`, and the same nginx front end, so existing
sessions and clients keep working. From the `docker/` directory:

```sh
# 1. Stop and disable the systemd service so nothing writes the database.
sudo systemctl stop noplin
sudo systemctl disable noplin

# 2. Copy the existing state (sqlite db, secret.key, backups) into ./data.
mkdir -p data backups
sudo cp -a /var/lib/noplin/. data/

# 3. Hand it to the container's user (both mounts).
sudo chown -R 65532:65532 data backups
```

If the systemd instance kept its backups under `/var/lib/noplin/backups`, they
came across in step 2 inside `data/`; move them into `backups/` if you want them
under the dedicated mount, or just leave them — new snapshots will land in
`backups/` regardless.

Then set `NOPLIN_BASE_URL` in `.env` to the **same** URL the systemd instance
used (cookies and CSRF checks compare against it; sessions themselves live in the
copied database), and because `secret.key` was copied over, stored 2FA secrets
remain readable too. Leave nginx untouched — it already proxies to
`127.0.0.1:22300`. Finally:

```sh
docker compose up -d
```

Verify with the healthcheck and `curl http://127.0.0.1:22300/api/ping` as in
[First run](#first-run).

## Upgrades & rollback

```sh
# 1. On the build host: rebuild and copy the new tarball over.
make docker-release
scp docker/dist/noplin-<newver>-distroless-amd64.tar.gz server:

# 2. On the server: load the new image and recreate the container.
docker load -i noplin-<newver>-distroless-amd64.tar.gz
docker compose up -d      # recreates noplin on the new image
```

`docker compose up -d` recreates the container on the new image and the server
applies any pending database migrations automatically at startup.

**Rollback:** load the previous tarball and `docker compose up -d` again. This is
only safe if the newer version did **not** run new migrations — a rolled-back
older binary cannot read a schema a newer migration has already advanced. Keep
the pre-upgrade backup (a SQLite snapshot, or a `pg_dump`/`mariadb-dump`) if you
might need to roll back across a migration.

## Metrics

Noplin can serve a Prometheus `/metrics` endpoint on a **separate** listener
(never the public app port). It's off by default. To enable it in the container:

1. In [`docker/docker-compose.yml`](docker/docker-compose.yml), uncomment the
   three `NOPLIN_METRICS_*` environment lines **and** the
   `"127.0.0.1:9101:9101"` line under `ports:`. Set `NOPLIN_METRICS_TOKEN` to a
   long random bearer token.
2. Apply it:

   ```sh
   docker compose up -d
   ```

3. Scrape it (from the host, or through an SSH tunnel / private network):

   ```sh
   curl -H 'Authorization: Bearer <token>' http://127.0.0.1:9101/metrics
   ```

The metrics port stays on loopback and is **not** proxied by the public nginx
vhost. See [Metrics](README.md#metrics) for the exposed series and a Prometheus
scrape-config example.

## Hardening notes

The compose service mirrors the sandboxing of the systemd unit
([`deploy/noplin.service`](deploy/noplin.service)). The mapping:

| compose ([`docker/docker-compose.yml`](docker/docker-compose.yml)) | systemd equivalent | effect |
| --- | --- | --- |
| `read_only: true` | `ProtectSystem=strict` | root filesystem is read-only |
| `tmpfs: /tmp (size=1g)` | `PrivateTmp=true` | private writable `/tmp` |
| `cap_drop: [ALL]` | `CapabilityBoundingSet=` | no Linux capabilities |
| `security_opt: no-new-privileges:true` | `NoNewPrivileges=true` | no privilege escalation via exec |
| `user: "65532:65532"` | `User=noplin` | runs unprivileged, non-root |
| `init: true` | (systemd is PID 1) | proper signal/zombie handling |
| `secrets:` (file) → RO bind mount at `/run/secrets` | `LoadCredential=` / `0400` cred file | password delivered read-only, compatible with `read_only: true` |

Only `/data` and `/backups` (the mounts) and `/tmp` (tmpfs) are writable; the
read-only secret mount at `/run/secrets` is compatible with the `read_only: true`
root filesystem. The `/tmp` tmpfs is sized at 1 GiB because the web JEX importer
spools uploads there — raise `size=` in the compose file if you import very large
archives.

## Local testing without HTTPS

For a quick trial run on a workstation with no TLS, the app normally **refuses**
to start in `prod` with insecure cookies (a browser behind plain HTTP would never
send back a `Secure` cookie, so login would silently fail). For a throwaway local
experiment only, override that by adding to the service's `environment:` in
[`docker/docker-compose.yml`](docker/docker-compose.yml) (or exporting them before
`docker compose up`):

```yaml
NOPLIN_ENV: dev
NOPLIN_WEB_SECURE_COOKIES: "false"
```

and set `NOPLIN_BASE_URL=http://127.0.0.1:22300` in `.env`. **Never do this in
production** — cleartext session cookies are sniffable on a real network. Revert
both before any real deployment.

## Troubleshooting

- **`permission denied` writing `/data`** — the host directory isn't owned by the
  container's user. `sudo chown -R 65532:65532 data backups`, or set
  `NOPLIN_RUN_AS` in `.env` to a uid:gid that owns them.

- **`exec format error` / container won't start** — you loaded a tarball for the
  wrong architecture. Check with
  `docker image inspect --format '{{.Architecture}}' noplin:latest` and compare
  to the server's `uname -m` (`x86_64`→`amd64`, `aarch64`→`arm64`). Load the
  matching tarball (see [Overview & variants](#overview--variants)).

- **Container reported `unhealthy`** — the healthcheck can't reach `/api/ping`.
  Read the logs: `docker logs noplin`. Common causes are a bad `NOPLIN_BASE_URL`
  refusal at startup, a database it can't open, or a `/data` permission problem.

- **Login loops / CSRF or "forbidden" errors in the browser** — `NOPLIN_BASE_URL`
  doesn't match the URL the browser actually uses (scheme + host). The web UI
  compares the request Origin/Referer against `base_url`; fix the value in `.env`
  and `docker compose up -d`.

- **`docker exec noplin sh` → `executable file not found`** — expected on the
  distroless image (no shell). Use the `-alpine` variant for an interactive
  shell, or run the binary directly (`docker exec noplin noplin ...`), which
  works on both variants.

- **2FA logins fail after a move or restore** — a different `secret.key` is in
  use, so stored TOTP secrets can no longer be decrypted. Preserve
  `data/secret.key` across moves (or set `NOPLIN_SECRET_KEY` explicitly) so the
  server key is stable.

- **Secret file: `permission denied` reading `/run/secrets/db_password`** — the
  host file `docker/secrets/db_password` isn't readable by the container's user.
  It must be owned by `65532` (or your `NOPLIN_RUN_AS` uid) with at least owner
  read: `sudo chown 65532:65532 secrets/db_password && sudo chmod 0400
  secrets/db_password`. Compose preserves the host owner/mode on the mount, so
  fixing it on the host fixes it in the container after a restart.

- **The database ignores a changed password secret** — the postgres/mariadb image
  only applies `*_PASSWORD_FILE` at the **first** initialization of its data
  volume. Editing `secrets/db_password` afterward does not change the password in
  an existing volume; you must `ALTER USER`/`SET PASSWORD` inside the DB (or
  recreate the volume), then restart noplin. See
  [Rotating the database password](#rotating-the-database-password).

- **MariaDB won't start: `parseTime` / `collation` error** — Noplin refuses a
  MySQL DSN that doesn't set `parseTime=false&collation=utf8mb4_bin`, erroring
  with `db: mysql dsn must not set parseTime=true …` or `db: mysql dsn collation
  must be utf8mb4_bin, got …`. Keep those two parameters in `NOPLIN_DB_DSN` (see
  [DSN formats](README.md#dsn-formats)).

- **`db.password`/`password_file` rejected** — quoting the exact messages so you
  can match them:
  - `error: db.password/db.password_file require db.driver postgres or mysql (sqlite has no password)` — you set a DB password with the sqlite driver; SQLite has no password. Remove it.
  - `error: db.password and db.password_file are mutually exclusive` — both the literal and the file form are set. Use one.
  - `error: db: read db.password_file: open /nonexistent: no such file or directory` — the path in `NOPLIN_DB_PASSWORD_FILE` doesn't exist in the container. Confirm the secret is declared and mounted (it lands at `/run/secrets/db_password`).
