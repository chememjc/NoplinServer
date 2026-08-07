# Noplin Security Audit Report

**Date:** 2026-08-07 (initial) · **Updated:** 2026-08-07 for **v1.0.3** remediation  
**Target:** Noplin Server (distroless amd64 Docker)  
**Method:** White-box review + live dynamic testing; remediation tracked below  

---

## 1. Executive summary (v1.0.3)

### Verdict: **Ready for public VPS deploy** (with nginx + Let's Encrypt + loopback)

v1.0.3 closes the P0 items from the audit and the selected P1 items, **without changing Joplin sync wire behavior** (API remains password + session; no API 2FA).

| Area | Status after v1.0.3 |
|------|---------------------|
| Rate limiter fail-open under map flood | **Fixed** (fail closed) |
| Login/public-share limit hits in audit + admin email options | **Fixed** |
| API `public_key` account enumeration | **Fixed** |
| Disable without session revoke | **Fixed** |
| Bcrypt concurrency cap | **Fixed** (default 4) |
| Public share GET rate limit | **Fixed** (default 5× login budget, env-tunable) |
| Share API ignoring expiry | **Fixed** (`PublicNoteShare` chokepoint) |
| Shared item size vs owner limit | **Fixed** |
| Admin password policy + force reset | **Fixed** (web) |
| User session list / revoke | **Fixed** (`/account`) |
| API password-only / no 2FA | **Accepted residual** (Joplin protocol) |

### Residual attack surface (still accept or mitigate operationally)

1. **Sync API is password-only** — Joplin clients cannot do TOTP. Mitigate with strong passwords, optional force password change (web), session revoke on `/account`, short `session_ttl_hours`.  
2. **Publish links are capability URLs** — anyone with the link can read (optional password).  
3. **Share invite account oracle** — still rate-limited by design.  
4. **Authenticated write floods / SQLite single-writer** — quotas and size limits help; multi-tenant DoS remains operational.  
5. **Misconfigured bind / trusted_proxies** — keep `127.0.0.1:22300` and narrow CIDRs.  
6. **Host compromise** — volume secrets (`secret.key`, DB) readable by root/uid 65532.  

---

## 2. Why `127.0.0.1:22300` (loopback publish)

Docker + nginx **do not magically isolate** the app. Isolation depends on **what is published on the host**:

| Binding | Effect |
|---------|--------|
| `0.0.0.0:22300` or bare `22300:22300` | Cleartext app on the public IP — **bypasses** nginx TLS/HSTS |
| `127.0.0.1:22300:22300` (default) | Only local processes (nginx) reach the app |

Further hardening: host firewall allow only 80/443; never publish 22300/9101 to WAN; optional fail2ban on nginx; metrics on loopback + token.

---

## 3. Findings vs v1.0.3 remediation

| ID | Severity | Title | v1.0.3 |
|----|----------|-------|--------|
| H-01 | High | Rate limiter fail-open when map full | **Fixed** — `Allow` fails closed; unit test |
| H-02 | High | API password-only / no 2FA | **Accepted** — Joplin compatibility |
| H-03 | High | Multi-IP bcrypt CPU | **Mitigated** — `login_bcrypt_concurrency` (default 4) |
| H-04 | High* | Over-broad trusted_proxies | Ops / docs |
| M-01 | Medium | `public_key` enumeration | **Fixed** — empty 200 for unknown |
| M-02 | Medium | Disable does not revoke sessions | **Fixed** — web + CLI |
| M-03 | Medium | Shared size uses editor limit | **Fixed** — owner `MaxItemSize` |
| M-05 | Medium | Public share GET unlimited | **Fixed** — 5× limiter + env |
| L-01 | Low | Share API ignores expiry | **Fixed** — `PublicNoteShare` |
| — | — | Password policy admin-configurable | **Added** |
| — | — | Force password change (user/all) | **Added** |
| — | — | Account session list/revoke | **Added** |
| — | — | Rate-limit audit + admin email alerts | **Added** |

\*Config-dependent.

---

## 4. Joplin client compatibility (v1.0.3)

Unchanged wire:

- `POST /api/sessions` → `{id, user_id}`  
- `X-API-AUTH` sessions, 403 on auth failure  
- Item/delta/locks/batch/shares paths  

Intentionally still blocked for Joplin until web password change: `MustChangePassword` users (force-reset).

---

## 5. Production checklist (unchanged essentials)

- [ ] `NOPLIN_BIND=127.0.0.1:22300`  
- [ ] nginx + Let's Encrypt from `deploy/nginx-noplin.conf`  
- [ ] `NOPLIN_BASE_URL=https://…` exact public host  
- [ ] Narrow `NOPLIN_SECURITY_TRUSTED_PROXIES`  
- [ ] Metrics loopback + token if enabled  
- [ ] Strong admin password; optional tighter password policy in Admin → Settings  
- [ ] Optional security alert email toggles (SMTP required)  

---

*Original dynamic lab notes and agent reports remain valid for methodology; this file is the living status for operators.*
