# local-deploy

**Zero-downtime Docker deploys to your own server over SSH.** `local-deploy` builds your app's image on
your machine, sends it straight to the server (no registry), starts it next to the running release,
and switches nginx to it once it is healthy.

[![CI](https://github.com/geneowak/local-deploy/actions/workflows/ci.yml/badge.svg)](https://github.com/geneowak/local-deploy/actions/workflows/ci.yml)
[![Go Version](https://img.shields.io/badge/Go-1.27+-00ADD8?logo=go)](go.mod)
[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](LICENSE)

> `local-deploy` is pre-1.0. Command names and settings may still change between minor versions.

**Here for the GitHub Action?** Set up the server and deploy once from your machine
([Quickstart](#quickstart)), then let `local-deploy ci setup` write the workflow and its secrets:
[Deploying from CI](#deploying-from-ci).

## Contents

1. [Why](#why)
2. [How it works](#how-it-works)
3. [Requirements](#requirements)
4. [Install](#install)
5. [Quickstart](#quickstart)
6. [Never commit env files](#never-commit-env-files)
7. [Commands](#commands)
8. [Configuration](#configuration)
9. [App drivers](#app-drivers)
10. [The compose file](#the-compose-file)
11. [Custom nginx templates](#custom-nginx-templates)
12. [Several sites on one server](#several-sites-on-one-server)
13. [Root access on the server](#root-access-on-the-server)
14. [Which release is live](#which-release-is-live)
15. [Rollback, destroy and cleanup](#rollback-destroy-and-cleanup)
16. [Deploying from CI](#deploying-from-ci)
17. [Contributing](#contributing)

## Why

A small VPS can run a production web app, its database and its workers, but often runs out of memory
or disk while *building* them (`npm run build`, `composer install`, `go build`). `local-deploy` builds
where you have resources, and needs nothing on the server beyond standard packages:

- **No registry.** The image goes over SSH: `docker save | gzip | ssh … docker load`, or a resumable
  upload on flaky links.
- **No agent.** Everything runs from your machine over SSH. `init` installs Docker, nginx, Certbot and
  UFW on the server; nothing runs there between deploys.
- **Docker Compose describes the app.** Your `docker-compose.deploy.yml` lists the app, its database,
  cache and workers.

Features:

- Blue-green releases: the new release starts in the idle slot on a loopback port, must answer its health
  path with 200, and only then receives traffic. `nginx -t` checks every change, and a failing change is
  reverted.
- Workers that run the app image (`image: ${APP_IMAGE}`) move to the new release right after the switch.
- Let's Encrypt certificates for the domain and its aliases, with redirects to the main domain.
- Several sites per server, with automatic port allocation and domain conflict checks.
- Drivers for Laravel, single-page apps, Hugo sites, Go services, and any other Dockerized HTTP app.
- Guard rails: one operation per site at a time, rollback rules for apps that migrate databases,
  refusal to publish database ports past the firewall, and a two-step teardown.

## How it works

```text
Your machine                                      Server (over SSH)
────────────                                      ─────────────────
read .env.deploy.<env>, validate the project
lock the site ──────────────────────────────────► .deploy.lock held until the command ends
docker build for the server's platform
send the image ─────────────────────────────────► docker load <site>-app:<time>-<commit>
merge the app env ──────────────────────────────► shared/.env.next (0600), server-only keys kept
                                                  docker-compose.yml.next
                                                  start backing services that are not running
                                                  release command once, e.g. migrations
                                                  start the idle slot, e.g. app-green on 127.0.0.1:8081
poll http://127.0.0.1:8081/<health> via SSH ────► 200 OK
                                                  nginx site and upstream → 8081, nginx -t, reload
                                                  commit: state.json saved,
                                                  .next files become the live ones
                                                  workers move to the new image,
                                                  old slot stopped, old images pruned
```

Until it commits, a release only writes staged files (`*.next` and `docker-compose.release.yml`).
If the release command, the new slot, its health check, `DEPLOY_POST_START_CMD`, the nginx change or
saving `state.json` fails, `local-deploy` moves traffic back if it had moved, prints the slot's last
100 log lines, removes the slot and the staged files, and leaves the live release, its files and
`state.json` as they were. A slot whose container stops, or restarts more than twice, fails
at once instead of waiting for the health timeout.

A deploy that is cut off (a killed process, a lost connection) leaves the live release serving too.
If traffic had just moved, the next deploy first moves it back to the recorded release, then
continues. The site's lock is released within two minutes.

Moving traffic reloads nginx. Requests in progress finish, and nginx closes idle connections, which
browsers reopen by themselves. An API client that reuses HTTP/2 connections must do the same: one that
never retries (curl before version 8, for example) can see a request fail at that moment.

After the commit the release is live. If renaming the staged files, moving the workers, stopping the
old slot or `--setup-ssl` fails then, the deploy reports which steps failed with a command to retry each one, and exits non-zero.

Backing services (databases, caches) are started when missing and otherwise left running, so a deploy
never restarts the database. Before the release command runs, the deploy waits until they run and pass
their healthcheck. Give a database one: without it, the first migration can come too early. To apply a changed backing-service configuration, deploy with
`--recreate-backing`, which recreates the changed ones. That includes a new image version, so
upgrading a database is always a decision of yours. [docs/architecture.md](docs/architecture.md)
has the details.

## Requirements

**Your machine** (or a CI runner):

- Docker with BuildKit (Docker Desktop, OrbStack, Colima or Docker Engine).
- SSH key access to the server: `ssh-agent`, `~/.ssh/id_ed25519`, `~/.ssh/id_rsa`, an `IdentityFile` in
  `~/.ssh/config`, or `DEPLOY_SSH_KEY_FILE` (see [Connecting over SSH](#connecting-over-ssh)).
  Password logins are not supported.
- Go 1.27+, only to build `local-deploy` from source.

**The server:**

- Ubuntu 22.04 or 24.04 LTS, or Debian 12, `x86_64` or `arm64`. The end-to-end tests run on all three.
- A user with `sudo` (`DEPLOY_USER`), for `init`. Passwordless sudo, or `local-deploy` asks for the
  password once and sends it over stdin. Deploys afterwards need no password: see
  [Root access on the server](#root-access-on-the-server).
- Nothing else: `local-deploy init` installs Docker, the Compose plugin, nginx, Certbot and UFW.

## Install

Download a release for Linux or macOS (`amd64` or `arm64`) from the
[releases page](https://github.com/geneowak/local-deploy/releases), and check it before running it:

```sh
v=0.1.0-beta.3; os=$(uname -s | tr A-Z a-z); arch=$(uname -m | sed 's/x86_64/amd64/;s/aarch64/arm64/')
base=https://github.com/geneowak/local-deploy/releases/download/v$v
curl -fsSLO "$base/local-deploy_${v}_${os}_${arch}.tar.gz" -O "$base/checksums.txt"
sha256sum --ignore-missing -c checksums.txt   # macOS: shasum -a 256 --ignore-missing -c checksums.txt
tar -xzf "local-deploy_${v}_${os}_${arch}.tar.gz" local-deploy && sudo mv local-deploy /usr/local/bin/
```

`checksums.txt` is signed without keys by the release workflow. With
[cosign](https://docs.sigstore.dev/cosign/system_config/installation/), check that it came from this
repository:

```sh
curl -fsSLO "$base/checksums.txt.sigstore.json"
cosign verify-blob --bundle checksums.txt.sigstore.json checksums.txt \
  --certificate-identity "https://github.com/geneowak/local-deploy/.github/workflows/release.yml@refs/tags/v$v" \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```

Or install with Go (any Go from 1.21 downloads the 1.27 toolchain the module needs), or build from
source:

```sh
go install github.com/geneowak/local-deploy@latest

git clone https://github.com/geneowak/local-deploy.git && cd local-deploy
go build -trimpath -o local-deploy . && sudo mv local-deploy /usr/local/bin/
```

Check it, and optionally enable shell completion:

```sh
local-deploy version
local-deploy completion zsh > "${fpath[1]}/_local-deploy"   # or bash, fish, powershell
```

### Upgrading

When a newer version exists, commands end with a notice. Nothing is installed until you ask:

```sh
local-deploy upgrade            # the newest version
local-deploy upgrade --check    # only say whether there is one
local-deploy upgrade v0.1.0-beta.3   # this version, also an older one
local-deploy upgrade main       # the newest commit, built with Go
```

Running a beta such as `v0.1.0-beta.3`, you are offered newer betas as well as releases. Running a
release, you are offered releases only.

`upgrade` replaces the binary you ran: with a release download checked against its `checksums.txt`, or
with `go install` if that is how it was installed. The new binary must run before it takes the old
one's place. A binary built with `go build` in a working copy is left alone. A development version, installed with
Go from a commit, moves to the newest commit, and to releases once a newer one is out.

`local-deploy` asks GitHub for the newest version at most once a day, in the background, so no command
waits for it. It never does in CI, without a terminal, or with `--no-tty` or `--output json`; set
`LOCAL_DEPLOY_NO_UPDATE_CHECK=1` to turn it off everywhere. CI keeps the version its workflow pins.

## Quickstart

Run `local-deploy` from your app's root directory.

```sh
cd my-laravel-app

# 1. Add a Dockerfile, .dockerignore, docker-compose.deploy.yml and .env.deploy.example,
#    and the .gitignore rules for env files. `local-deploy drivers` lists the app types.
local-deploy setup laravel

# 2. Create the environment's env file and fill in DEPLOY_HOST, DEPLOY_DOMAIN, APP_KEY, …
cp .env.deploy.example .env.deploy.production
chmod 600 .env.deploy.production

# 3. Prepare the server once: Docker, nginx, Certbot, firewall, site directory.
local-deploy init -e production

# 4. Check the project and the server without changing anything.
local-deploy check -e production

# 5. Build, ship, switch traffic, then get a certificate.
local-deploy deploy -e production --setup-ssl

# 6. See what is live.
local-deploy status -e production
```

With only one `.env.deploy.<env>` file in the project, `-e` is optional.

## Never commit env files

An `.env.deploy.<env>` file holds your server's address, SSH user, domains and paths, and usually
secrets: app keys, database passwords, sometimes an SSH key or sudo password. Anyone who can read
your repository, now or in any future fork or leak, would learn how to reach your server.

`local-deploy` protects these files in four ways:

1. `setup` adds `.env.deploy*` (and `!.env.deploy.example`) to `.gitignore`.
2. Commands **refuse to load** an env file that git tracks, or that sits in a git work tree without
   being ignored, and print the command that fixes it.
3. A warning asks for `chmod 600` when an env file holding credentials is readable by other users.
4. `check` and `deploy` **refuse to build** when an `.env.deploy*` file would be sent to `docker build`,
   where `COPY . .` would bake it into the image. Every scaffold ships a `.dockerignore` that excludes
   `.env`, `.env.*` and `.env.deploy*`.

Commit `.env.deploy.example` with placeholder values only. If an env file was ever committed, remove it
with `git rm --cached`, and **rotate every secret it held**: removing it from git does not remove it from
history or from clones.

For CI, keep the env file in your CI system's secret store, not in the repository; see
[Deploying from CI](#deploying-from-ci).

## Commands

```text
local-deploy <command> [-e <env>] [flags]
```

| Command | What it does |
| :--- | :--- |
| `drivers` | List the app drivers. |
| `setup <app>` | Add the driver's scaffold to the project. `--with-nginx` also copies the nginx templates to `.deploy/nginx/`; `--force` replaces existing files. |
| `init` | Prepare the server: Docker, nginx, Certbot, UFW (`--ufw=false` to skip), the privileged helper (`--no-helper` to skip), the site directory and its ports. Safe to re-run; re-running it is also how a site switches to another driver. |
| `check` | Validate the project and check the server, changing nothing. |
| `deploy` | Build, ship and switch traffic to a new release. Needs a prior `init`. `--setup-ssl` gets a certificate afterwards; `--cache-from`/`--cache-to` pass a build cache to `docker build`. |
| `status` | Show the live release and where it came from, the last five deploys, rollbacks and destroys, slot health, containers and certificate. `--output json` for scripts. |
| `logs` | Show container logs: the live slot by default, `--service <name>`, or `--all`; `-f` to follow. |
| `rollback` | Move traffic back to the previous release, if the driver allows it. |
| `ssl` | Get or renew a Let's Encrypt certificate and serve the site over HTTPS. It first rewrites the site's nginx files, replacing edits made on the server. Certbot answers the challenge from a webroot, so it never edits nginx files, and reloads nginx after each automatic renewal. |
| `destroy` | Take the site offline but keep its data, so that `deploy` brings it back. |
| `cleanup` | After `destroy`, permanently delete the site's volumes, data and certificates. |
| `ci setup --provider github\|gitlab` | Optional, for [deploys from CI](#deploying-from-ci): create a deploy key that can only reach this site, and print the secrets a pipeline needs. `--apply` stores them with `gh` or `glab`; `--write-workflow` writes the workflow file. |
| `ci rotate`, `ci list`, `ci revoke <date>\|--all` | Replace, show or remove the site's CI deploy keys. |
| `version` | Print the version. |
| `upgrade [version]` | Replace `local-deploy` with the newest version, or the one given; `--check` only looks. See [Upgrading](#upgrading). |

Global flags:

| Flag | Meaning |
| :--- | :--- |
| `-e, --env <env>` | Load `.env.deploy.<env>`. |
| `-c, --config <path>` | Load this env file instead. |
| `-v, --verbose` | Stream `docker build` output. |
| `-o, --output json` | When the command ends, print a result object on stdout: `command`, `ok`, `exit_code`, `error`, `hint`, `domain`, `release` (slot, image, commit, …), `status` (from `status`), `warnings`, `duration_ms`. Progress stays on stderr. For `check`, `init`, `deploy`, `status`, `rollback`, `ssl`, `destroy`, `cleanup` and the `ci` commands (`ci` holds their outcome). |
| `--no-tty` | Never prompt, plain output. The default in CI. |
| `--lock-timeout <duration>` | Wait this long for another operation on the same site to finish, for example `10m`. Without it, a second command fails at once; in CI it waits 10 minutes. |

Commands that change the server ask for confirmation; `--force` skips it. Without a terminal, they
fail instead of guessing, and the error says which flag to pass. `local-deploy <command> --help`
lists every flag.

In CI (`CI`, `GITHUB_ACTIONS` or `GITLAB_CI` set to `true`), a few more rules apply:

- `init`, `ssl` and the `ci` commands refuse to run unless `--allow-ci` is passed.
- `destroy` and `cleanup` need `--confirm-domain=<domain>`, and `cleanup` also needs
  `DEPLOY_ALLOW_CI_CLEANUP=true` in the env file.
- The server's host key must be pinned with `DEPLOY_SSH_KNOWN_HOSTS`.
- In GitHub Actions, each step is a collapsible log group, warnings and the error become
  annotations, and the outcome is added to the job summary. In GitLab CI, each step is a
  collapsible section.

Exit codes:

<!-- exit-codes:start (generated by `go test ./internal/cli -run TestReadmeExitCodes -update`) -->
| Code | Meaning |
| :---: | :--- |
| 0 | Success |
| 1 | Any other error, such as a failed SSH connection or build |
| 2 | The command line or the env file is wrong |
| 3 | Another operation held the site's lock past `--lock-timeout` |
| 4 | A pre-flight check failed; nothing changed |
| 5 | The new release failed and was undone; the live release kept serving |
| 6 | The release is live, but steps after the switch failed; the error lists commands to retry them |
| 7 | Refused: by a rule (rollback policy, CI rules) or a declined confirmation |
<!-- exit-codes:end -->

## Configuration

### Env files

Keep one gitignored file per environment in the project root:

```text
.env.deploy.staging      local-deploy deploy -e staging
.env.deploy.production   local-deploy deploy -e production
.env.deploy.example      committed template, never loaded
```

- Keys starting with `DEPLOY_` configure `local-deploy` and are **never** sent to the server.
  Unknown `DEPLOY_*` keys are errors, with a suggestion for typos.
- Every other key is app env. It is merged into the server's `shared/.env`, which the containers load.

### Settings

<!-- settings-table:start (generated by `go test ./internal/config -run TestReadmeSettingsTable -update`) -->
| Key | Default | Description |
| :--- | :--- | :--- |
| `DEPLOY_APP` | **required** | App driver: `laravel`, `spa`, `hugo`, `go` or `generic` (see `local-deploy drivers`) |
| `DEPLOY_HOST` | **required** | Server IP address, hostname, or a `Host` alias from `~/.ssh/config` |
| `DEPLOY_USER` | **required** | SSH login user; also the sudo user ¹ |
| `DEPLOY_PORT` | `Port` from `~/.ssh/config`, else `22` | SSH port |
| `DEPLOY_DOMAIN` | **required** | Primary public domain, e.g. `example.com` |
| `DEPLOY_DOMAIN_ALIASES` | — | Comma-separated extra domains (e.g. `www.example.com`), included in the certificate |
| `DEPLOY_REDIRECT_ALIASES` | `true` | `true` redirects aliases to `DEPLOY_DOMAIN` (301); `false` serves the app on them |
| `DEPLOY_SSH_KEY` | ssh-agent, then `~/.ssh/id_ed25519`, `~/.ssh/id_rsa` | Private key content: PEM, or base64-encoded PEM (so CI systems can mask it) ¹ ² |
| `DEPLOY_SSH_KEY_FILE` | — | Path to a private key (`~` is expanded) ¹ |
| `DEPLOY_SSH_KEY_PASSPHRASE` | prompt when interactive | Passphrase of an encrypted key ¹ ² |
| `DEPLOY_SSH_KNOWN_HOSTS` | `~/.ssh/known_hosts`, asking on first use | Pinned `known_hosts` line(s) for the server; other host keys are rejected ¹ |
| `DEPLOY_SSH_KNOWN_HOSTS_FILE` | — | File with pinned `known_hosts` line(s) ¹ |
| `DEPLOY_SUDO_PASSWORD` | passwordless sudo, else prompt when interactive | Sudo password of `DEPLOY_USER`; sent over stdin only ¹ ² |
| `DEPLOY_SUDO_PASSWORD_FILE` | — | File containing the sudo password ¹ |
| `DEPLOY_PRIVILEGE` | `auto` | How deploys run their few root actions: `helper` (the helper `init` installs, no password), `sudo` (with `DEPLOY_SUDO_PASSWORD` or passwordless sudo), or `auto`: the helper when installed |
| `DEPLOY_PLATFORM` | `auto` | Image platform; `auto` matches the server's `uname -m`. Multi-platform lists are rejected |
| `DEPLOY_DOCKERFILE` | `Dockerfile` | Dockerfile path, relative to the project |
| `DEPLOY_COMPOSE_FILE` | `docker-compose.deploy.yml` | Compose file path, relative to the project |
| `DEPLOY_ENV_UNSET` | — | Comma-separated app env keys that deploys delete from the server's `shared/.env`, for example a retired secret |
| `DEPLOY_BUILD_ARGS` | — | Comma-separated env keys passed as `--build-arg`, on top of the driver's prefixes |
| `DEPLOY_TRANSFER_MODE` | `stream` | `stream` pipes the image over SSH; `file` uploads a resumable archive (for flaky links) |
| `DEPLOY_PATH` | `/opt/deployments` | Base directory on the server; each site lives in `<path>/<site>`, the domain with dots as `_` (`example_com`) |
| `DEPLOY_WEBSERVER` | `nginx` | Reverse proxy on the server (only `nginx` today) |
| `DEPLOY_NGINX_TEMPLATE_DIR` | `.deploy/nginx` | Project directory whose `*.conf.tmpl` files override the driver's nginx templates |
| `DEPLOY_CLIENT_MAX_BODY_SIZE` | driver | nginx `client_max_body_size`, e.g. `50m` |
| `DEPLOY_SSL_EMAIL` | — | Let's Encrypt account email, for notices about the account; without one, Certbot registers without an email |
| `DEPLOY_UFW` | `true` | Let `init` allow the SSH port, 80 and 443 in UFW and enable it; `false` when a cloud firewall is used |
| `DEPLOY_CONTAINER_PORT` | driver | Port the `app` container listens on |
| `DEPLOY_CONTAINER_UID` | driver | Container user ID, used to own the site's `data/` paths |
| `DEPLOY_CONTAINER_GID` | driver | Container group ID, used to own the site's `data/` paths |
| `DEPLOY_BLUE_PORT` | allocated by `init` | Host port (on 127.0.0.1) of the blue slot; set together with `DEPLOY_GREEN_PORT` |
| `DEPLOY_GREEN_PORT` | allocated by `init` | Host port (on 127.0.0.1) of the green slot |
| `DEPLOY_HEALTH_PATH` | driver | HTTP path that must return 200 before traffic switches |
| `DEPLOY_HEALTH_TIMEOUT` | `60` | Seconds to wait for a healthy response |
| `DEPLOY_HEALTH_INTERVAL` | `2` | Seconds between health checks |
| `DEPLOY_HEALTH_INITIAL_DELAY` | `3` | Seconds to wait before the first health check |
| `DEPLOY_RELEASE_CMD` | driver | Command run once per release in a one-off container of the new image, after backing services start and before the new slot does, such as database migrations. The image's entrypoint, if any, must run its arguments; `none` disables the driver's default |
| `DEPLOY_POST_START_CMD` | — | Command run in the new `app` container after it is healthy, before traffic switches |
| `DEPLOY_KEEP_RELEASES` | `3` | Number of app images kept on the server |
| `DEPLOY_DISABLE_ROLLBACK` | driver | `true` blocks `rollback`; `false` allows it where the driver permits |
| `DEPLOY_ALLOW_CI_CLEANUP` | `false` | `true` lets `cleanup` run in CI (with `--confirm-domain`); it deletes the site's data |

¹ Credential: may be set in the env file **or** in the process environment (for example a CI secret), not both.  
² Secret: never printed. Keep the env file private with `chmod 600`.
<!-- settings-table:end -->

### How the env file is read and merged

- **Isolated parsing.** `${VAR}` only expands keys defined earlier in the same file, never your shell's
  environment. A `$` that refers to any other name is an error, because it would cut the value short.
  Single quotes keep `$` literal (`'$2y$10$…'`), and `#` inside quotes is not a comment.
- **Non-destructive merge.** `deploy` adds new keys, updates changed ones and **keeps keys that exist
  only on the server**, so secrets managed there are never wiped. Output lists key names, never values.
  `shared/.env` is written atomically with mode 0600.
- **Removing keys.** List them in `DEPLOY_ENV_UNSET=OLD_TOKEN,LEGACY_URL` and the next deploy deletes
  them from `shared/.env`, for example after rotating a secret out. A key cannot be both set and unset.
- **Required keys can stay on the server.** A driver's required keys (Laravel's `APP_KEY` and
  `APP_URL`) are checked against the merged result, before anything is built. Once a deploy has put
  them on the server, the env file used by later deploys, for example in CI, can leave them out.
- **Build-time variables are public.** Keys selected as build args (`VITE_*` and similar frontend
  prefixes, or `DEPLOY_BUILD_ARGS`) are compiled into browser bundles and stored in the image history.
  Never put secrets in them. Each one needs an `ARG` in the Dockerfile, or the deploy stops.

### Connecting over SSH

local-deploy has its own SSH client; it does not run `ssh`. It logs in with a key, chosen in this order:

1. `DEPLOY_SSH_KEY` (the key itself) or `DEPLOY_SSH_KEY_FILE`;
2. the first existing `IdentityFile` for the host in `~/.ssh/config`;
3. the keys in `ssh-agent`;
4. `~/.ssh/id_ed25519` and `~/.ssh/id_rsa`.

An encrypted key file whose key `ssh-agent` holds is used through the agent. Otherwise
`DEPLOY_SSH_KEY_PASSPHRASE` or a prompt unlocks it.

`DEPLOY_HOST` may be a `Host` alias from `~/.ssh/config`. local-deploy then uses its `HostName`,
`Port` and `IdentityFile`, and one `ProxyJump` hop (a bastion), unless a `DEPLOY_*` setting says
otherwise. Notes:
- `DEPLOY_USER` is required and wins over the entry's `User`. The bastion logs in as the user its
  `ProxyJump` names, else the `User` of its own entry, else `DEPLOY_USER`, with the same key.
- `ProxyCommand` and several `ProxyJump` hops are refused rather than ignored.
- If local-deploy cannot parse the file, it warns and uses only the `DEPLOY_*` settings. That
  happens with `Match` blocks other than `Match host` and `Match all`.
- Host keys are checked against `~/.ssh/known_hosts`, by `HostName`, as `ssh` does. A host seen for
  the first time is shown with its fingerprint and needs your confirmation. With
  `DEPLOY_SSH_KNOWN_HOSTS`, only the pinned keys are accepted, which must then include the bastion's.

### Platform

The image is built for the server's architecture only: `DEPLOY_PLATFORM=auto` reads `uname -m` on the
server before building. Multi-platform lists are rejected because a single server needs one image, and
the local Docker image store cannot export multi-platform images.

When the server's architecture differs from your machine's, for example an `arm64` server and an
`amd64` laptop or CI runner, Docker builds under QEMU emulation, which is often 5 to 20 times slower.
`check` and `deploy` warn about it. Build on a machine of the server's architecture where you can, or
in CI on a native runner (GitHub's `ubuntu-24.04-arm`).

`deploy --cache-from <source> --cache-to <destination>` pass a build cache to `docker build`, so CI
runners that start empty do not rebuild every layer. Examples: `type=gha` and `type=gha,mode=max` on
GitHub Actions (after `docker/setup-buildx-action`), or `type=local,src=.buildx-cache` and
`type=local,dest=.buildx-cache` with a cached directory.

## App drivers

`DEPLOY_APP` selects a driver. A driver supplies defaults, rollback rules, build-arg prefixes, nginx
templates and the scaffold that `setup` writes.

| | `laravel` | `spa` | `hugo` | `go` | `generic` |
| :--- | :--- | :--- | :--- | :--- | :--- |
| Scaffold runtime | Node 22 (Vite) + Composer 2 + `php:8.4-fpm-alpine` with nginx and supervisord | Node 22 build + `nginx-unprivileged:1.27-alpine` | official Hugo image + `nginx-unprivileged:1.27-alpine` | `golang:1.27-alpine` (static) + `alpine:3.21` | placeholder: bring your own Dockerfile |
| Container user, port | `1337:1000`, `8080` | `101:101`, `8080` | `101:101`, `8080` | `65532:65532`, `8080` | `10001:10001`, `8080` |
| Health path | `/up` | `/` | `/` | `/health` | `/` |
| Build args | `VITE_*` | `VITE_*`, `PUBLIC_*`, `REACT_APP_*`, `NEXT_PUBLIC_*`, `NUXT_PUBLIC_*` | `HUGO_*` | `BUILD_*`, plus `VERSION` and `COMMIT_SHA` (from git) | `DEPLOY_BUILD_ARGS` only |
| Max body size, stop grace | `50m`, 65 s | `5m`, 10 s | `1m`, 10 s | `20m`, 15 s | `10m`, 10 s |
| Release command | `php artisan migrate --force` | — | — | — | — |
| Rollback | forbidden: migrates, fix forward | allowed | allowed | guarded | guarded |

Laravel specifics:

- `APP_KEY` and `APP_URL` are required, in the env file or already on the server. When `APP_KEY` changes, the old key is added to
  `APP_PREVIOUS_KEYS` so existing sessions and encrypted data stay readable.
- **Trust the proxy.** nginx on the server ends HTTPS and passes requests on, so Laravel must trust it to
  know the visitor's address and that the page is served over HTTPS. Without this line in
  `bootstrap/app.php`, links and assets use `http://`, which browsers block, and all visitors share one
  rate limit. Nothing but nginx can reach the container, so trusting every proxy is safe:

  ```php
  ->withMiddleware(function (Middleware $middleware) {
      $middleware->trustProxies(at: '*');
  })
  ```
- `storage/` is bind-mounted from the server's `data/storage`, including the SQLite database at
  `storage/database/database.sqlite`, so data survives releases. The directories are created with the
  container user as owner before the app starts. Compiled views stay in the container, so that a new
  release does not replace those of the live one.
- Migrations run once per release as the release command, in a one-off container of the new image,
  before the new web container starts. A failed migration stops the deploy with the live release
  serving. Migrations must keep working with the live release (add columns first, drop them a
  release later), because a later failure does not undo them. Set `DEPLOY_RELEASE_CMD=none` to
  run them yourself.
- For uploads above 50 MB, raise both `DEPLOY_CLIENT_MAX_BODY_SIZE` and the limits in `docker/php.ini`.
- The scaffold's `start-container` caches config and enables SQLite WAL mode. Sidecars given a command
  (`queue:work`, `schedule:work`) only run that command.

Hugo specifics:

- `HUGO_BASEURL` in the env file replaces `baseURL` from `hugo.toml`, so each environment's feeds, sitemap
  and canonical links name its own domain. The example env file derives it from `DEPLOY_DOMAIN`.
- Set `HUGO_VERSION` to the version you write with (`hugo version`), as themes can break on another one.
- Any Hugo setting works as a `HUGO_*` key once the Dockerfile has an `ARG` for it. The scaffold declares
  `HUGO_ENVIRONMENT`, `HUGO_BUILDDRAFTS` and `HUGO_BUILDFUTURE`, for example to show drafts on staging.
- Themes can be a directory, a git submodule or a Hugo Module. Check submodules out first
  (`git submodule update --init --recursive`); the build stops when the site has no home page. In CI, see
  [Hugo themes and git history](docs/ci.md#hugo-themes-and-git-history).
- With `enableGitInfo = true`, delete the `.git` line from `.dockerignore`, so that the build can read the history.
- A post dated in the future appears with the first deploy after that date, not by itself.

New framework? See [docs/writing-a-driver.md](docs/writing-a-driver.md).

### HTTPS behind Cloudflare or another proxy

Let's Encrypt must reach `http://<domain>/.well-known/acme-challenge/` without a login. If the domain
is behind Cloudflare's proxy:

1. For the first certificate, set the DNS record to **DNS only**, then run `local-deploy ssl`. The site
   is public, without Cloudflare Access, for as long as the record stays that way.
2. Turn the proxy on again, and set SSL/TLS mode to **Full (strict)**.
3. With Cloudflare Access, add an application for the path `<domain>/.well-known/acme-challenge/*` with
   a **Bypass** policy for everyone, so that renewals get through.

## The compose file

Write a normal `docker-compose.deploy.yml`. There is no blue/green duplication to maintain:

```yaml
services:
  # The app: becomes app-blue and app-green on loopback ports.
  app:
    build: .
    volumes:
      - ./data/storage:/var/www/html/storage
    depends_on: [postgres, redis]

  # Backing services: a fixed image, started before the app, left running across releases.
  postgres:
    image: postgres:16-alpine
    environment:
      POSTGRES_DB: ${DB_DATABASE}
      POSTGRES_USER: ${DB_USERNAME}
      POSTGRES_PASSWORD: ${DB_PASSWORD}
    healthcheck:   # deploys wait for it, so that migrations find the database ready
      test: ["CMD", "pg_isready", "-h", "127.0.0.1", "-U", "${DB_USERNAME}"]
      interval: 5s
      retries: 12
    volumes:
      - postgres_data:/var/lib/postgresql/data
  redis:
    image: redis:7-alpine

  # Sidecars: the app image with another command, moved to each new release after the switch,
  # and removed when you delete them here.
  queue:
    image: ${APP_IMAGE}
    command: ["php", "artisan", "queue:work", "--sleep=3", "--tries=3", "--max-time=3600"]
    volumes:
      - ./data/storage:/var/www/html/storage
    depends_on: [redis]
  scheduler:
    image: ${APP_IMAGE}
    command: ["php", "artisan", "schedule:work"]
    depends_on: [redis]

volumes:
  postgres_data:
```

When a release replaces a sidecar, it gets SIGTERM and as long as the app to finish: the driver's stop
grace period (65 seconds for Laravel). Set `stop_grace_period` on a worker whose jobs take longer; after
it, the job is killed. Sidecars are replaced one at a time, so while one finishes its job, the others
keep working. A program without a SIGTERM handler ignores the signal as a container's first process, so
every deploy waits that long for it: give such a service `init: true`. Some base images ask for another
signal (`php:*-fpm` for SIGQUIT): put `STOPSIGNAL SIGTERM` in the Dockerfile, as the Laravel scaffold does.

Rules checked by `check` and `deploy`:

- Relative bind mounts may not leave the site directory with `..`; keep them under `./data/`, which
  outlives releases.
- Only the image and this file reach the server. A service that mounts another project file or loads its
  own `env_file` gets a warning: put config files into an image, and variables in `.env.deploy.<env>`.
- Only the `app` service may use `build:`.
- `container_name` is dropped from `app` and rejected on other services: names are global on a
  server and would clash between sites.
- **No public ports on non-app services.** On Linux, a published port such as `"5432:5432"` gets
  Docker `iptables` rules that bypass UFW, exposing the database to the internet. Leave out `ports:`
  so services talk over the compose network (`postgres:5432`), or bind to loopback
  (`"127.0.0.1:15432:5432"`) to reach it through an SSH tunnel. `--allow-public-ports` overrides the check.

## Custom nginx templates

Each driver has three nginx templates: `upstream.conf.tmpl`, `site_http.conf.tmpl` and
`site_ssl.conf.tmpl`. To add locations, rate limits or headers, copy them into the project:

```sh
local-deploy setup laravel --with-nginx     # writes .deploy/nginx/*.conf.tmpl
```

Each file in `.deploy/nginx/` (or `DEPLOY_NGINX_TEMPLATE_DIR`) replaces the driver's file of the same
name; the others keep the driver's version. Templates must work on nginx 1.18 and later. Every deploy
writes the site's nginx files, so change the templates, not the files on the server.

## Several sites on one server

Each site gets its own directory and its own pair of loopback ports:

```text
/opt/deployments/
├── example_com/            127.0.0.1:8080 (blue), 8081 (green)
│   ├── .deploy.lock
│   ├── state.json
│   ├── history.jsonl
│   ├── docker-compose.yml
│   ├── shared/.env
│   └── data/
├── admin_example_com/      8082, 8083
└── api_example_com/        8084, 8085
```

The site name is the domain with dots replaced by underscores, so two domains never share a directory.
`init` picks the next free pair by reading every site's `state.json` and the ports in use (`ss -tln`),
under a host-wide lock so two sites set up at once never get the same ports. It refuses domains or
aliases that another site already serves. Set `DEPLOY_BLUE_PORT` and `DEPLOY_GREEN_PORT` to choose the
ports yourself; a live site keeps its ports.

Every command checks that the site's `state.json` belongs to the env file's domain and driver before
changing anything. `DEPLOY_PATH` belongs to a `local-deploy` group with the deploy user in it, so
site directories and locks need no root. One deploy user per server is supported.

Requests for names no site serves, such as the server's bare IP address, get no response (nginx `444`)
instead of another site's pages.

## Root access on the server

`init`, `ssl` and `cleanup` need full root through `sudo`: they install packages, run Certbot and
delete files the containers own. Everything else runs as `DEPLOY_USER`, except a few small actions:
installing a site's nginx files, reloading nginx, preparing its `data/` paths and reading or deleting its
certificate. A helper script embedded in `local-deploy` performs these and validates every argument: it
acts only on sites under a `DEPLOY_PATH` that `init` registered in `/etc/local-deploy/deploy-paths`,
and refuses symlinks in `data/`.

`DEPLOY_PRIVILEGE` selects how the helper runs:

| Mode | How | Needs |
| :--- | :--- | :--- |
| `helper` | `init` installs it as `/usr/local/libexec/local-deploy/helper`, with a sudoers rule (checked with `visudo`) that lets `DEPLOY_USER` run that file, and nothing else, without a password | nothing at deploy time: no sudo password stored anywhere |
| `sudo` | the same script, passed to `sudo sh -c` | passwordless sudo, or `DEPLOY_SUDO_PASSWORD`, or a terminal to type it |
| `auto` (default) | `helper` when the installed helper matches this version, otherwise `sudo` | |

`init --no-helper`, or `DEPLOY_PRIVILEGE=sudo`, skips installing the helper. Re-running `init` after
upgrading `local-deploy` upgrades the helper; in `helper` mode, an outdated helper is an error that
says so. `check` and `status` show the mode in use. To remove the helper:
`sudo rm /usr/local/libexec/local-deploy/helper /etc/sudoers.d/local-deploy-<user>`.

Neither mode is a sandbox: `DEPLOY_USER` is in the `docker` group, which is root-equivalent on the
host. The helper keeps a root password out of your env files and CI secrets, and limits mistakes to
one site's files.

[docs/server-layout.md](docs/server-layout.md) lists every file `local-deploy` puts on the server,
its owner, and the command that writes it.

## Which release is live

Every deploy records where it came from, so you can tell which commit and which pipeline shipped what:

- **Image tags** are `<site>-app:<yyyymmdd-hhmmss>-<commit>`, with the first 7 characters of the git
  commit. A work tree with uncommitted changes gets `-dirty` instead, and a project outside git gets
  no suffix.
- **`state.json`** has a `release` (and `previous_release`) record: `commit`, `ref`, `dirty`,
  `ci_provider`, `ci_run_url`, `actor` and `deployed_at`. In GitHub Actions and GitLab CI they come
  from the pipeline's variables (`GITHUB_SHA`, `CI_JOB_URL`, …); locally from git and your login.
- **`history.jsonl`** in the site directory gets one line per deploy, rollback and destroy. `status`
  shows the last five; the file itself is never trimmed.

## Rollback, destroy and cleanup

### Rollback

`rollback` moves traffic back to the previous release. When rollback is enabled, a deploy stops the
previous slot instead of removing it, so it can be started again.
An older release may not work with a database that a newer one migrated, so drivers decide:

- **forbidden** (`laravel`): every release migrates; `rollback` always refuses. Fix forward with a new deploy.
- **guarded** (`go`, `generic`): refused unless `DEPLOY_DISABLE_ROLLBACK=false` is set **and** `--force` is
  passed, and then it still asks you to confirm the migration risk at a terminal, so it never runs
  unattended. Opt in only if every release can run against the previous release's schema.
- **allowed** (`spa`, `hugo`): an instant, health-checked switch back. `DEPLOY_DISABLE_ROLLBACK=true` blocks it.

### Destroy, then cleanup

Removing a site takes two commands, each asking you to type the domain (`--confirm-domain=<domain>`
or `--force` skips that):

1. **`destroy`** (recoverable) stops and removes the site's containers and networks, deletes its app
   images and its nginx files. It **keeps** named volumes, `data/`, `shared/.env`, `state.json` and the
   certificates. `deploy` brings the site back.
2. **`cleanup`** (permanent) only runs after `destroy`. It deletes the site's volumes, certificates and
   its directory under `DEPLOY_PATH`.

## What stays your job

- **Backups.** Nothing here copies your data off the server. Back up the databases (for example a nightly
  `docker compose exec -T postgres pg_dump …`) and `data/`, and keep `.env.deploy.<env>` somewhere safe.
- **Monitoring.** A deploy checks the health path once, until it answers. Point an uptime monitor at
  the site for the rest.
- **Disk space.** Images beyond `DEPLOY_KEEP_RELEASES` are pruned, and a Docker that `init` installed keeps
  at most 50 MB of logs per container. If Docker was there before, `init` leaves its settings alone: set
  `max-size` in `/etc/docker/daemon.json`, as Docker keeps logs forever by default.
- **System updates**, including Docker, nginx and reboots. Containers and nginx start again by themselves.

## Deploying from CI

Deploys from GitHub Actions or GitLab CI are optional: everything above works without them. CI runs
the same `deploy`, after `init` and a first deploy from your machine:

```sh
local-deploy ci setup -e production --provider github --write-workflow --apply
```

That creates a deploy key that can only reach this site, pins the server's host key from your own
verified connection, reduces the env file to a CI config without credentials or runtime secrets,
stores the secrets with `gh` (or `glab`) and writes `.github/workflows/deploy-production.yml`:

```yaml
- uses: geneowak/local-deploy@v0.1.0-beta.3
  with:
    version: v0.1.0-beta.3
    config: ${{ secrets.DEPLOY_CONFIG }}
    args: deploy --force
  env:
    DEPLOY_SSH_KEY: ${{ secrets.DEPLOY_SSH_KEY }}
    DEPLOY_SSH_KNOWN_HOSTS: ${{ secrets.DEPLOY_SSH_KNOWN_HOSTS }}
```

The deploy key is as powerful as root on your server. Before you rely on it, go through
[Protecting your secrets](docs/ci.md#protecting-your-secrets): where to store it on your GitHub or GitLab
plan, which repository settings to change, and what public logs show.

**[docs/ci.md](docs/ci.md)** is the guide. It covers GitHub Environments versus suffixed repository
secrets (for GitHub Free private repositories, with their caveats), GitLab variables and the
`templates/gitlab/deploy.yml` template, key rotation, network access, build caches and arm64
runners, the security model and troubleshooting.

## Contributing

Found a bug, or missing a feature or driver? Open an
[issue](https://github.com/geneowak/local-deploy/issues/new/choose). For questions and ideas, start a
[discussion](https://github.com/geneowak/local-deploy/discussions). Only collaborators can open pull
requests.

To work on the code, see [CONTRIBUTING.md](CONTRIBUTING.md) and [docs/architecture.md](docs/architecture.md). New drivers
start from [docs/writing-a-driver.md](docs/writing-a-driver.md). Changes are listed in
[CHANGELOG.md](CHANGELOG.md); everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).
Report vulnerabilities privately, as [SECURITY.md](SECURITY.md) describes.

## License

[Apache License 2.0](LICENSE).
