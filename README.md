# `local-deploy`

**Agentless, zero-downtime Docker Compose deployments over SSH — build locally, stream directly to your VPS, and cut over traffic with zero external container registries.**

[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go)](go.mod)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)

---

## Table of Contents

1. [Why `local-deploy`?](#why-local-deploy)
2. [Key Features](#key-features)
3. [How It Works](#how-it-works)
4. [Requirements](#requirements)
5. [Installation](#installation)
6. [Quickstart (5 Minutes)](#quickstart-5-minutes)
7. [CLI Command Reference](#cli-command-reference)
8. [Configuration & `.env` Pipeline](#configuration--env-pipeline)
9. [First-Party App Drivers (`laravel`, `spa`, `go`)](#first-party-app-drivers-laravel-spa-go)
10. [Docker Compose: Backing Services, Port Safety, & Smart Hybrid Sidecars](#docker-compose-backing-services-port-safety--smart-hybrid-sidecars)
11. [Customizing Host Nginx Templates](#customizing-host-nginx-templates)
12. [Multi-Site Hosting on a Single VPS](#multi-site-hosting-on-a-single-vps)
13. [Safety Guarantees: Migration-Safe Rollbacks & Two-Step Teardown](#safety-guarantees-migration-safe-rollbacks--two-step-teardown)
14. [CI/CD Usage (GitHub Actions)](#cicd-usage-github-actions)
15. [License](#license)

---

## Why `local-deploy`?

Small cloud VPS instances ($4–$8/mo, 1–2 GB RAM, 1–2 vCPUs) can comfortably **run** production web applications (Laravel, SPAs, Go APIs, PostgreSQL, Redis), yet routinely run out of memory, CPU credits, or disk space when **building** Docker images (`npm run build`, `composer install`, `go build`) on the server.

`local-deploy` solves this without requiring external Docker registries, Kubernetes, or paid PaaS platforms:

- **Build Locally, Stream Over SSH**: Builds a single-architecture Linux image on your developer machine or CI runner (auto-detecting `x86_64` vs `arm64` on the target server) and pipes `docker save | gzip` directly into `docker load` over SSH—using **zero temporary disk space** on both laptop and server.
- **Agentless Server Operation**: Runs purely on the client machine over native SSH (`golang.org/x/crypto/ssh`). Nothing custom is installed on your VPS beyond standard Ubuntu/Debian packages (`docker`, `nginx`, `certbot`, optional `ufw`).
- **Docker Compose as Single Source of Truth**: Define your `app` container, volumes, backing databases/caches (`postgres`, `redis`), and background workers in a clean `docker-compose.deploy.yml`.

---

## Key Features

- **Zero-Downtime Blue-Green Switching**: Automatically transforms your `app` service into isolated `app-blue` and `app-green` Compose profiles bound to `127.0.0.1` ports, polls HTTP health directly through an SSH TCP tunnel, and reloads host Nginx atomically (`nginx -t` validated with automatic config rollback on error).
- **Smart Hybrid Sidecars (`image: ${APP_IMAGE}`)**: Queue workers, Laravel Horizon, schedulers, or WebSocket servers (`reverb`) sharing `${APP_IMAGE}` stay untouched while the new web slot is health-checked, then rolling-update immediately after Nginx switches traffic.
- **Framework-Aware Drivers (`laravel`, `spa`, `go`)**: Built-in build-arg verification (`VITE_*`, `PUBLIC_*`, `REACT_APP_*`, `NEXT_PUBLIC_*`, `NUXT_PUBLIC_*`, `BUILD_*`), automatic Laravel `APP_KEY` -> `APP_PREVIOUS_KEYS` rotation, non-root `:8080` production templates, and tailored host Nginx configs.
- **Secure `.env` Isolation & Non-Destructive Merges**: `DEPLOY_*` tool settings are stripped before touching the server; `.env` variable expansion never leaks your local shell environment; server `shared/.env` merges never delete existing server-only secrets.
- **Docker UFW Bypass Protection**: Blocks non-`127.0.0.1` host port bindings (e.g., `"5432:5432"`) on backing services during pre-flight checks before Docker's `iptables` rules can expose databases publicly around UFW.
- **Let's Encrypt HTTPS & `www` Redirects**: Built-in SAN certificate provisioning covering primary domains and `DEPLOY_DOMAIN_ALIASES` (`www`), with automatic HTTP->HTTPS and alias->canonical `301` redirects.
- **Multi-Site Ready**: Host multiple apps on one VPS with automatic non-overlapping port pair allocation (`8080/8081`, `8082/8083`, ...) and cross-site domain/port conflict detection.
- **Production Guardrails**: Remote advisory `flock` deployment locking, migration-safe rollback enforcement (blocking unsafe rollbacks on apps that auto-migrate), and two-phase teardown (`destroy` -> `cleanup`).

---

## How It Works

```text
Developer Machine / CI                             Ubuntu / Debian VPS (over SSH)
──────────────────────                             ──────────────────────────────
1. Parse .env.deploy.<env> (isolated)
2. Validate Dockerfile ARGs & Compose ports
3. Acquire remote flock (.deploy.lock) ──────────► Exclusive deploy lock held
4. Detect remote `uname -m` (amd64 / arm64)
5. `docker build --platform linux/<arch>`
6. Stream `docker save | gzip` ──────────────────► 7. `docker load` (<domain>-app:<timestamp>)
8. Merge & rotate secrets in memory ─────────────► 9. Write shared/.env atomically (0600)
10. Generate blue/green/sidecars Compose YAML ───► 11. Ensure backing services up (`postgres`, `redis`)
                                                   12. Start inactive slot (e.g. `app-green` on 127.0.0.1:8081)
13. Poll HTTP 200 over SSH TCP tunnel ───────────► 14. 127.0.0.1:8081/up -> 200 OK
                                                   15. Update Nginx upstream -> 8081 (`nginx -t && reload`)
                                                   16. Rolling-update `${APP_IMAGE}` sidecars (if any)
                                                   17. Save state.json & stop/clean outgoing slot
                                                   18. Prune old image tags (keep last N)
```

> **Failure Guarantee**: If container startup, the SSH-tunneled health check, `DEPLOY_POST_START_CMD`, or `nginx -t` fails, `local-deploy` prints the last 100 lines of container logs from the failed target slot, removes the failed container, and leaves live traffic, `state.json`, and running workers completely untouched.

---

## Requirements

### Client Machine (Laptop or CI Runner)
- **Docker** (Docker Desktop, OrbStack, Colima, or Linux Docker Engine with BuildKit / `buildx`)
- **SSH Key Access** to the target server (`ssh-agent`, `~/.ssh/id_ed25519`, `~/.ssh/id_rsa`, or `DEPLOY_SSH_KEY_PATH`)
- **Go 1.27+** (only if building `local-deploy` from source)

### Target Server (VPS)
- **Ubuntu 22.04 / 24.04 LTS** or **Debian 12+** (`x86_64` or `arm64` / `aarch64`)
- An SSH user (`DEPLOY_USER`) with `sudo` privileges (`NOPASSWD` or password-based—`local-deploy` prompts once securely via hidden terminal input when needed)
- **Nothing else pre-installed** — `local-deploy <app> init` installs Docker Engine, Docker Compose plugin, Nginx, Certbot, and UFW idempotently.

---

## Installation

### Install with `go install`
```bash
go install github.com/geneowak/local-deploy@latest
```

### Build from Source
```bash
git clone https://github.com/geneowak/local-deploy.git
cd local-deploy
go build -trimpath -ldflags="-s -w -X github.com/geneowak/local-deploy/cmd.Version=v0.1.0" -o local-deploy .
sudo mv local-deploy /usr/local/bin/
```

Verify installation and enable shell autocompletion:
```bash
local-deploy version
local-deploy completion zsh > "${fpath[1]}/_local-deploy" # or bash / fish
```

---

## Quickstart (5 Minutes)

Always run `local-deploy` from the **root directory of the application** you want to deploy (`laravel`, `spa`, or `go`):

```bash
cd /path/to/my-laravel-app

# 1. Scaffold production Dockerfile, docker-compose.deploy.yml, & .env.deploy.example
#    (Automatically adds .env.deploy* protection rules to .gitignore)
local-deploy laravel setup

# 2. Create your environment-specific deployment config
cp .env.deploy.example .env.deploy.production
# Edit .env.deploy.production -> set DEPLOY_HOST, DEPLOY_USER, DEPLOY_DOMAIN, APP_KEY, etc.

# 3. Provision a fresh VPS once (Docker, Nginx, Certbot, UFW, directories, ports)
local-deploy laravel init --env production

# 4. Run a read-only pre-flight audit of local files, build args, ports, & SSH
local-deploy laravel check --env production

# 5. Build locally, stream over SSH, health-check, cut over Nginx, & enable Let's Encrypt HTTPS!
local-deploy laravel deploy --env production --setup-ssl

# 6. Check live slot health, SSL expiry, and container status anytime
local-deploy laravel status --env production
```

---

## CLI Command Reference

All operational commands are namespaced by `<app-type>` (`laravel`, `spa`, or `go`), alongside top-level `version` and `completion` utilities:

```text
local-deploy <app-type> <command> [flags]
```

### Global Flags

Available on every `<app-type>` command:

| Flag | Description |
| :--- | :--- |
| `-e, --env <name>` | Loads `.env.deploy.<name>` from the current directory (defaults to `.env.deploy` when omitted). |
| `-c, --config <path>` | Explicit path to an env config file (overrides `--env`). |
| `-v, --verbose` | Stream full underlying command output (`docker build`, SSH output). |
| `--no-tty` | Disable interactive TUI animations and prompts (automatically enabled when `CI=true` or stdout is not a TTY). |

### Subcommands per `<app-type>`

| Command | Key Flags | What It Does |
| :--- | :--- | :--- |
| **`setup`** | `--force`, `--with-nginx` | Scaffolds reference `Dockerfile`, `docker-compose.deploy.yml`, `.env.deploy.example`, and `docker/*` helpers into the project root (plus editable host Nginx templates in `.deploy/nginx/` when `--with-nginx` is passed). **Aborts immediately if any file already exists** unless `--force` is passed and confirmed interactively (`y/N`). Updates `.gitignore` idempotently. |
| **`init`** | `--force`, `--ufw`, `--no-ufw` | One-time idempotent server bootstrap: installs Docker Engine + Compose plugin, Nginx, and Certbot; adds `DEPLOY_USER` to the `docker` group; configures UFW (`22`/`80`/`443` unless `--no-ufw`); creates `/opt/deployments/<domain>/`; allocates `blue`/`green` ports; writes initial HTTP Nginx config. |
| **`check`** | `--platform`, `--allow-public-ports` | Read-only pre-flight audit: validates local `Dockerfile` `ARG` parity with build-time env vars, `docker-compose.deploy.yml` schema & `0.0.0.0` port safety, Nginx template syntax, local Docker daemon, SSH & `sudo` access, remote `uname -m` parity, and host port/domain conflicts. |
| **`deploy`** | `--force`, `--platform`, `--transfer=stream\|file`, `--setup-ssl`, `--ssl-email`, `--allow-public-ports`, `--keep-releases` | Builds single-arch image locally, transfers to VPS (`stream` zero-disk pipe by default, or resumable `file` upload for flaky connections), safely merges `shared/.env`, ensures backing services are up, boots inactive `app-<slot>`, polls health via SSH tunnel, switches Nginx upstream, updates `${APP_IMAGE}` sidecars, cleans up old slot/images, and optionally runs SSL setup (`--setup-ssl`). |
| **`status`** | `--json` | Inspects `state.json`, `app-blue` & `app-green` containers, live HTTP health latency per running slot, backing & sidecar services, Let's Encrypt certificate status/expiry date, and retained image count (card view or `--json`). |
| **`ssl`** | `--force`, `--email` | Standalone Let's Encrypt HTTPS provisioning (for `DEPLOY_DOMAIN` and all `DEPLOY_DOMAIN_ALIASES` after DNS points to your server). Validates with `nginx -t` and automatically restores the previous config if validation fails. |
| **`logs`** | `-f, --follow`, `--tail <n>` (`100`), `--service <name>`, `--all` | Streams container logs over SSH. Defaults to the currently active `app-<slot>`; pass `--service redis` for a specific service or `--all` for all Compose containers. |
| **`rollback`** | `--force` | Reverts traffic to the previous slot and syncs `${APP_IMAGE}` sidecars **when safe**: unconditionally blocked on `laravel` (fix-forward only); blocked by default on `go` (requires `DEPLOY_DISABLE_ROLLBACK=false` + `--force` + interactive migration-risk confirmation); enabled by default on `spa`. |
| **`destroy`** | `--force` | **Recoverable teardown**: requires typing `DEPLOY_DOMAIN` interactively (unless `--force`). Removes containers, `<domain>-app:*` images, and active Nginx configs while **preserving** Docker volumes, `data/`, `shared/.env`, `state.json`, and SSL certs—so a single `deploy` restores everything. |
| **`cleanup`** | `--force` | **Permanent purge (must run after `destroy`)**: verifies that `destroy` was executed first (failing if any containers, app images, or Nginx files remain), requires typing `DEPLOY_DOMAIN`, then permanently deletes Docker volumes, SSL certificates, and `/opt/deployments/<domain>/`. |

---

## Configuration & `.env` Pipeline

### Environment File Naming
Keep one file per target environment in your project root (all `.env.deploy*` files except `.env.deploy.example` are git-ignored automatically by `setup`):

```text
.env.deploy.staging     ──► local-deploy laravel deploy --env staging
.env.deploy.production  ──► local-deploy laravel deploy --env production
.env.deploy             ──► default when --env is omitted
```

> **Tip for multi-environment teams**: Omit bare `.env.deploy` so developers must always pass `--env staging` or `--env production` explicitly.

### Strict Separation: `DEPLOY_*` vs. Application Secrets
- Every variable starting with `DEPLOY_` configures `local-deploy` itself and is **stripped** before generating the server's runtime `shared/.env` file.
- Every variable **without** the `DEPLOY_` prefix is treated as an application variable.

### `DEPLOY_*` Settings Reference

| Variable | Required | Default | Description |
| :--- | :---: | :--- | :--- |
| `DEPLOY_HOST` | **Yes** | — | Target VPS IP address or hostname |
| `DEPLOY_USER` | **Yes** | — | SSH login user (must have `sudo` privileges) |
| `DEPLOY_DOMAIN` | **Yes** | — | Canonical public domain (e.g., `find-mass.com` or `staging.find-mass.com`) |
| `DEPLOY_DOMAIN_ALIASES` | No | `""` | Comma-separated alias domains (e.g., `www.find-mass.com`) included in Certbot SAN certs & Nginx |
| `DEPLOY_REDIRECT_ALIASES` | No | `true` | `true` `301`-redirects aliases to `DEPLOY_DOMAIN`; `false` serves the app on aliases directly |
| `DEPLOY_PORT` | No | `22` | Remote SSH port |
| `DEPLOY_SSH_KEY_PATH` | No | Auto (`ssh-agent`, `~/.ssh/id_ed25519`, `~/.ssh/id_rsa`) | Path to private SSH key (`~` expanded; encrypted keys prompt for passphrase) |
| `DEPLOY_PATH` | No | `/opt/deployments` | Base server directory (`${DEPLOY_PATH}/<sanitized-domain>`) |
| `DEPLOY_PLATFORM` | No | `auto` | Target single `docker build --platform`. `auto` detects remote `uname -m` (`linux/amd64` or `linux/arm64`). Comma-separated multi-arch strings are rejected |
| `DEPLOY_DOCKERFILE` | No | `Dockerfile` | Path to Dockerfile relative to project root |
| `DEPLOY_COMPOSE_FILE` | No | `docker-compose.deploy.yml` | Path to Compose file relative to project root |
| `DEPLOY_WEBSERVER` | No | `nginx` | Host reverse proxy (`nginx` in v1) |
| `DEPLOY_NGINX_TEMPLATE_DIR` | No | `.deploy/nginx` | Optional repo directory overriding `upstream.conf.tmpl`, `site_http.conf.tmpl`, or `site_ssl.conf.tmpl` |
| `DEPLOY_CONTAINER_PORT` | No | `8080` | Unprivileged internal HTTP port exposed by the `app` container |
| `DEPLOY_CONTAINER_UID` | No | Driver (`1337` / `101` / `65532`) | Non-root container UID for host bind-mount ownership |
| `DEPLOY_CONTAINER_GID` | No | Driver (`1000` / `101` / `65532`) | Non-root container GID for host bind-mount ownership |
| `DEPLOY_BLUE_PORT` | No | Auto (`8080`, `8082`, ...) | Explicit `127.0.0.1` host port for the `blue` slot |
| `DEPLOY_GREEN_PORT` | No | Auto (`8081`, `8083`, ...) | Explicit `127.0.0.1` host port for the `green` slot |
| `DEPLOY_HEALTH_PATH` | No | Driver (`/up`, `/`, `/health`) | HTTP endpoint polled over SSH tunnel before switching traffic |
| `DEPLOY_HEALTH_TIMEOUT` | No | `60` | Max seconds to wait for HTTP `200 OK` during health checks |
| `DEPLOY_HEALTH_INTERVAL` | No | `2` | Seconds between health check polls |
| `DEPLOY_HEALTH_INITIAL_DELAY` | No | `3` | Grace period (seconds) before first health poll |
| `DEPLOY_KEEP_RELEASES` | No | `3` | Number of recent `<domain>-app:<tag>` images retained on the server |
| `DEPLOY_DISABLE_ROLLBACK` | No | Driver (`true` Laravel/Go, `false` SPA) | Controls whether `rollback` is disabled (always `true` on `laravel`) |
| `DEPLOY_TRANSFER_MODE` | No | `stream` | `stream` (zero-disk SSH pipe) or `file` (resumable `.tar.gz` upload for high-packet-loss links) |
| `DEPLOY_UFW` | No | `true` | Configure UFW (`22`/`80`/`443`) during `init`; set `false` when using AWS/Cloud Security Groups |
| `DEPLOY_SSL_EMAIL` | No | `admin@${DEPLOY_DOMAIN}` | Let's Encrypt registration and certificate expiry notification email |
| `DEPLOY_CLIENT_MAX_BODY_SIZE` | No | Driver (`50m` / `5m` / `20m`) | Host Nginx `client_max_body_size` |
| `DEPLOY_BUILD_ARGS` | No | `""` | Extra comma-separated env variable names to pass as `--build-arg` |
| `DEPLOY_POST_START_CMD` | No | `""` | Optional command executed via `docker compose exec -T` after health check passes, before Nginx cutover |

### Why `DEPLOY_PLATFORM` Uses Single-Arch + `auto` Detection
`local-deploy` builds locally and streams a single image directly to a single known VPS (`DEPLOY_HOST`). Passing multi-architecture lists like `linux/amd64,linux/arm64` fails on standard local Docker daemons (`docker exporter does not currently support exporting manifest lists`) and doubles both QEMU build time and SSH upload size for no benefit. Instead, `DEPLOY_PLATFORM=auto` queries `uname -m` on your server over SSH before building and verifies there is never an architecture mismatch.

### Isolated `.env` Parsing & Safe Server-Side Merge
1. **Zero Local Shell Leakage**: `.env.deploy.<env>` is parsed via `compose-go/v2/dotenv.ParseWithLookup` in strict isolation—`${VAR}` references only expand variables defined earlier in the *same* file, never your laptop's `os.Getenv()`. Single-quoted values (like bcrypt `'$2y$10$...'`) preserve literal `$` characters, and `#` inside quotes is never truncated as a comment.
2. **Non-Destructive Server Merge**: During `deploy`, `local-deploy` reads `/opt/deployments/<domain>/shared/.env` over SSH, **adds** new keys, **updates** changed keys, and **retains** keys that exist only on the server (so server-managed secrets are never wiped). Only variable **names** are logged—values are never printed—and `shared/.env` is written atomically with `chmod 0600`.
3. **Build-Time Frontend Variable Security (`VITE_*`, `PUBLIC_*`, `REACT_APP_*`, `NEXT_PUBLIC_*`, `NUXT_PUBLIC_*`)**:
   - Build-time frontend variables are statically compiled into public browser JavaScript bundles **and** recorded in `docker history`.
   - **Never** store private server API keys or database credentials under frontend build-time prefixes.
   - Changing a build-time variable requires running `deploy` so assets are re-bundled.

---

## First-Party App Drivers (`laravel`, `spa`, `go`)

| Capability | `laravel` | `spa` | `go` |
| :--- | :--- | :--- | :--- |
| **Scaffolded Runtime** | Node 22 Vite + Composer 2 + `php:8.4-fpm-alpine` + Nginx + `supervisord` | Node 22 build + `nginxinc/nginx-unprivileged:1.27-alpine` | `golang:1.27-alpine` (`CGO_ENABLED=0`) + `alpine:3.21` |
| **Container User & Port** | `1337:1000` on `:8080` | `101:101` on `:8080` | `65532:65532` on `:8080` |
| **Default Health Path** | `/up` | `/` | `/health` |
| **Auto Build Args** | `VITE_*` (verified against `Dockerfile` `ARG`s) | `VITE_*`, `PUBLIC_*`, `REACT_APP_*`, `NEXT_PUBLIC_*`, `NUXT_PUBLIC_*` | `BUILD_*` + auto `VERSION`, `COMMIT_SHA` (`git`), `BUILD_TIME` |
| **Max Body Size** | `50m` (`stop_grace_period: 65s`) | `5m` (`stop_grace_period: 10s`) | `20m` (`stop_grace_period: 15s`) |
| **Host Nginx Tuning** | `TrustProxies` `X-Forwarded-*` headers, WebSocket upgrades (Reverb), `60s` PHP timeouts, dotfile protection | `Permissions-Policy` & SPA security headers, `15s` timeouts | Upstream `keepalive 32;`, `proxy_buffering off` / `proxy_request_buffering off` for SSE/streaming, WebSockets |
| **Rollback Policy** | **Forbidden** (auto-migrates on boot; deploy forward) | **Allowed** (instant zero-downtime slot swap) | **Guarded** (blocked by default; requires `DEPLOY_DISABLE_ROLLBACK=false` + `--force` + confirmation) |

### Extra `laravel` Driver Automation
- **Zero-Downtime `APP_KEY` Rotation**: Whenever `APP_KEY` changes between your local `.env.deploy.<env>` and the server's `shared/.env`, `local-deploy` automatically prepends the previous key into comma-separated `APP_PREVIOUS_KEYS` (deduplicated) so Laravel continues decrypting existing cookies and encrypted database columns without disruption.
- **Storage & SQLite Pre-Initialization**: Pre-creates `data/storage/{app/public,framework/{sessions,views,cache},logs}` with `1337:1000` ownership and pre-`touch`es any bind-mounted `.sqlite` file (`0664`) before `docker compose up` runs—preventing Docker from auto-creating `database.sqlite` as a root-owned directory. The scaffolded `start-container` also applies SQLite concurrency pragmas (`WAL`, `synchronous=NORMAL`, `busy_timeout=5000`, `foreign_keys=ON`).

---

## Docker Compose: Backing Services, Port Safety, & Smart Hybrid Sidecars

You write a standard `docker-compose.deploy.yml` in your repo—no manual `blue`/`green` duplication required:

```yaml
services:
  # 1. Web App (Required): automatically cloned into `app-blue` and `app-green`
  app:
    build: .
    volumes:
      - ./data/storage:/var/www/html/storage
    depends_on:
      - postgres
      - redis

  # 2. Backing Services (Fixed upstream image): started before `app`, never restarted on cutover
  postgres:
    image: postgres:16-alpine
    environment:
      POSTGRES_DB: ${DB_DATABASE}
      POSTGRES_USER: ${DB_USERNAME}
      POSTGRES_PASSWORD: ${DB_PASSWORD}
    volumes:
      - postgres_data:/var/lib/postgresql/data

  redis:
    image: redis:7-alpine
    volumes:
      - redis_data:/data

  # 3. Smart Hybrid Sidecars (`image: ${APP_IMAGE}`): rolling-restarted ONLY AFTER Nginx switches traffic!
  queue:
    image: ${APP_IMAGE}
    command: ["php", "artisan", "queue:work", "--sleep=3", "--tries=3", "--max-time=3600"]
    volumes:
      - ./data/storage:/var/www/html/storage
    depends_on:
      - redis

volumes:
  postgres_data:
  redis_data:
```

### Preventing the Linux Docker + UFW Firewall Bypass
On Linux, publishing `"5432:5432"` (`0.0.0.0:5432`) on a container inserts `iptables` rules ahead of UFW, exposing PostgreSQL or Redis to the public internet even when UFW blocks port `5432`.

`local-deploy` inspects all services via `compose-go` during `check` and `deploy` and **fails immediately** if any non-`app` service publishes a port without `127.0.0.1:` (unless `--allow-public-ports` is explicitly passed):
- **Recommended**: Omit `ports:` on `postgres`/`redis` so containers talk over the internal Compose network (`postgres:5432`, `redis:6379`).
- **SSH Tunnel Access (e.g., TablePlus / DBeaver)**: Bind strictly to loopback (`"127.0.0.1:15432:5432"`).

---

## Customizing Host Nginx Templates

Each driver (`laravel`, `spa`, `go`) embeds its own production host Nginx templates (`upstream.conf.tmpl`, `site_http.conf.tmpl`, `site_ssl.conf.tmpl`).

When a specific project needs custom `location` blocks, rate limiting, or headers, export the driver's templates into `.deploy/nginx/`:

```bash
local-deploy laravel setup --with-nginx
```

During `check`, `init`, `deploy`, and `ssl`, `local-deploy` resolves each template file individually:
1. `<project-root>/.deploy/nginx/<template>.conf.tmpl` (or `DEPLOY_NGINX_TEMPLATE_DIR`) if present,
2. Otherwise falls back to the driver's built-in embedded template.

---

## Multi-Site Hosting on a Single VPS

You can deploy multiple Laravel, SPA, and Go applications onto the **same VPS** without manual port bookkeeping:

```text
/opt/deployments/
├── find-mass-com/          # Allocated 127.0.0.1:8080 (blue) & 8081 (green)
│   ├── .deploy.lock
│   ├── state.json
│   ├── docker-compose.yml
│   ├── shared/.env
│   └── data/
├── admin-find-mass-com/    # Allocated 127.0.0.1:8082 (blue) & 8083 (green)
└── api-find-mass-com/      # Allocated 127.0.0.1:8084 (blue) & 8085 (green)
```

During `init`, `check`, and `deploy`, `local-deploy` scans `/opt/deployments/*/state.json` plus active `ss -tlnH` TCP listeners on the host to automatically assign the next free even/odd port pair and reject overlapping domains or `DEPLOY_DOMAIN_ALIASES` before touching running containers.

---

## Safety Guarantees: Migration-Safe Rollbacks & Two-Step Teardown

### Why Database-Migrating Apps Enforce Fix-Forward
Rolling an application container back to `v1` after `v2` has already executed schema migrations against a live production database is one of the most common causes of severe outages and data corruption:

- **`laravel` (`RollbackForbidden`)**: Because the Laravel runtime runs `php artisan migrate --force` on container startup, `local-deploy laravel rollback` always refuses to run (even with `--force`) and instructs you to **deploy forward** (`local-deploy laravel deploy`).
- **`go` (`RollbackGuarded`)**: Blocked by default (`DEPLOY_DISABLE_ROLLBACK=true`). Stateless Go services or teams practicing strict expand/contract migrations can opt in by setting `DEPLOY_DISABLE_ROLLBACK=false` **and** passing `--force`, which still prompts interactively in TTY mode to confirm migration safety.
- **`spa` (`RollbackAllowed`)**: Static SPAs have no database schema, so `local-deploy spa rollback` performs an instant health-checked blue/green revert.

### Recoverable `destroy` vs. Permanent `cleanup`
Decommissioning a site on a shared VPS is intentionally split into two guarded commands, each requiring you to type the exact `DEPLOY_DOMAIN` interactively to confirm:

1. **`local-deploy <app> destroy --env production` (Recoverable)**:
   - Stops & removes project containers and networks (**without** `--volumes`), deletes `<domain>-app:*` images, and removes active Nginx site/upstream files so the server never returns `502 Bad Gateway`.
   - **Preserves** named Docker volumes (PostgreSQL/Redis data), `data/`, `shared/.env`, `state.json`, and Let's Encrypt TLS certificates.
   - Made a mistake? Run `local-deploy <app> deploy --env production` and your entire app + HTTPS config comes right back online with zero data loss.
2. **`local-deploy <app> cleanup --env production` (Irreversible)**:
   - **Must be run after `destroy`**—aborts immediately with an error if any containers, app images, or active Nginx files still exist.
   - Permanently deletes project Docker volumes, Let's Encrypt certificates, and `/opt/deployments/<sanitized-domain>/`.

---

## CI/CD Usage (GitHub Actions)

`local-deploy` automatically detects `CI=true` (disabling TUI animations) and supports non-interactive execution via `--force`:

```yaml
name: Deploy Production

on:
  push:
    branches: [main]

jobs:
  deploy:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

      - uses: actions/setup-go@v5
        with:
          go-version: "1.27.x"

      - name: Install local-deploy
        run: go install github.com/geneowak/local-deploy@latest

      - name: Configure SSH Key & Known Hosts
        run: |
          mkdir -p ~/.ssh && chmod 700 ~/.ssh
          printf '%s\n' "${{ secrets.DEPLOY_SSH_KEY }}" > ~/.ssh/id_ed25519
          chmod 600 ~/.ssh/id_ed25519
          ssh-keyscan -p "${{ vars.DEPLOY_PORT || 22 }}" -H "${{ secrets.DEPLOY_HOST }}" >> ~/.ssh/known_hosts

      - name: Write .env.deploy.production
        run: printf '%s\n' "${{ secrets.ENV_DEPLOY_PRODUCTION }}" > .env.deploy.production

      - name: Deploy Zero-Downtime Release
        run: local-deploy laravel deploy --env production --force
```

---

## License

Licensed under the [Apache License, Version 2.0](LICENSE).

