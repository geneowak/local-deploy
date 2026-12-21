# Architecture

`local-deploy` is one Go binary. It reads a project's `.env.deploy.<env>` file, builds the app's
image with the local Docker, sends it to one server over SSH, and runs it there with Docker Compose
behind the server's nginx. Nothing runs on the server between deploys.

This page is the map for contributors: what each package does, which packages may import which,
and what a deploy does step by step.

## Packages

| Package | Responsibility |
| :--- | :--- |
| `main` | Sets up signal handling, calls `cli.Execute`, prints `error:` and `hint:` lines and picks the exit code. |
| `internal/cli` | Cobra wiring only. Parses flags, loads the config, connects over SSH, builds `deploy.Deps` and calls one `deploy` function per command. |
| `internal/deploy` | The engine: `Init`, `Check`, `Deploy`, `Status`, `Logs`, `Rollback`, `SSL`, `Destroy`, `Cleanup`. Talks to the server only through the `Host`, `Proxy` and `Docker` interfaces. |
| `internal/config` | Env-file parsing (isolated from the process env), the table of `DEPLOY_*` settings, env-file safety checks, and the merge into the server's `shared/.env`. |
| `internal/driver` | The driver API: a `Driver` is data (defaults, rollback policy, build-arg prefixes, paths, templates, scaffold) plus a few pure hooks. Standard library only. |
| `internal/driver/drivertest` | The conformance suite every driver passes. |
| `internal/drivers` | `Builtin`, the list of compiled-in drivers, and one package per driver. |
| `internal/compose` | Validates the project's `docker-compose.deploy.yml` and turns it into the server-side file with `app-blue` and `app-green`. Bytes in, bytes out. |
| `internal/proxy` | The `Proxy` seam and its nginx implementation: renders templates, writes the site files, switches the upstream, runs Certbot. |
| `internal/remote` | The SSH client: key and agent auth, host-key checking, sudo over stdin, file read/write, the site lock, the host platform. |
| `internal/docker` | The local Docker CLI: daemon check, build, image export, and the build-context guard that keeps env files out of images. |
| `internal/setup` | Writes a driver's scaffold into a project and adds the `.gitignore` rules for env files. |
| `internal/ui` | The terminal: progress output, prompts, transfer progress, errors with hints. Everything goes to stderr, so stdout carries only command output (`status --json`, `logs`). |

## Import rules

`architecture_test.go` enforces these rules on every `go test ./...` run:

```text
cli ─► deploy ─► {compose, proxy, docker, driver, config, ui}
cli ─► {remote, setup}            (only cli connects; deploy sees a Host interface)
setup ─► {config, driver, ui}
drivers/<x> ─► driver             (a driver imports nothing else from internal/)
driver ─► standard library only
remote, docker, compose, proxy, config, ui ─► no other internal package
```

Each rule keeps a package simple to read and test alone. `deploy` runs against fakes in its tests
because it never sees an SSH connection. A driver change cannot reach the engine's internals. When you
add a package, add it to the `layers` table in `architecture_test.go`; the test fails until you do.

## One command, end to end

```text
local-deploy deploy -e production
  │
  ├─ cli     load .env.deploy.production (refuse it if git tracks it or does not ignore it)
  │          parse DEPLOY_* settings, pick the driver from DEPLOY_APP
  │          resolve templates: .deploy/nginx/ overrides on top of the driver's
  │          connect over SSH (known_hosts checked), build deploy.Deps and deploy.Site
  │
  └─ deploy.Deploy
       validate   compose file, Dockerfile ARGs, driver rules, build context (no .env.deploy*)
       confirm    unless --force; refuse when not interactive
       lock       flock on the site directory: one operation per site at a time
       build      docker build for the server's platform (uname -m), tagged <site>-app:<time>
       transfer   docker save | ssh docker load, or a resumable file upload
       stage      merge the env into shared/.env.next; write docker-compose.yml.next
                  (the next live file) and docker-compose.release.yml (the same
                  services, loading shared/.env.next, for this release's containers);
                  create data/ paths
       backing    start backing services that are not running (--recreate-backing
                  recreates changed ones)
       release    run DEPLOY_RELEASE_CMD once in a one-off container of the new image
       start      start the new image in the idle slot (blue or green), poll its health
                  path, failing at once if the container stops or keeps restarting,
                  then run DEPLOY_POST_START_CMD in it
       cutover    point the nginx upstream at the new slot and reload nginx
       commit     state.json, written atomically, records the new slot: the point
                  of no return
       follow-up  rename the .next files over shared/.env and docker-compose.yml,
                  move sidecars to the new image, stop the old slot (kept for
                  rollback when the driver allows it), prune old images, --setup-ssl
```

If a step up to `commit` fails, `abort` moves traffic back if it had moved, removes the new slot
and the staged files, and the live release keeps serving with its files and `state.json`
unchanged. The release command is not undone, so migrations must work with the live release.
Follow-up failures do not undo the release: `Deploy` returns `ErrFollowUp`, with a hint listing a
command to retry each failed step. The tests in `internal/deploy` check this with scripted failures.

## On the server

```text
/opt/deployments/<site>/        DEPLOY_PATH/<domain with dots replaced by underscores>
├── .deploy.lock                held while a command runs
├── state.json                  slots, ports, live and previous image
├── docker-compose.yml          generated from docker-compose.deploy.yml
├── docker-compose.yml.next     a release in progress: the next docker-compose.yml
├── docker-compose.release.yml  a release in progress: runs its containers with .env.next
├── shared/.env                 runtime env (mode 0600); keys only on the server are kept
├── shared/.env.next            a release in progress
└── data/                       bind mounts that outlive releases
```

nginx files live in `/etc/nginx/conf.d/<site>-upstream.conf` and `/etc/nginx/sites-available/<site>.conf`,
linked from `sites-enabled/`.
Certificates are Certbot's, in `/etc/letsencrypt/live/<domain>/`.

## Where to change things

| To… | Look in |
| :--- | :--- |
| add a framework | `internal/drivers/<name>/` and `drivers.Builtin`; see [writing-a-driver.md](writing-a-driver.md) |
| add a `DEPLOY_*` setting | the `settings` table in `internal/config/settings.go`, then `go test ./internal/config -run TestReadmeSettingsTable -update` |
| add a command | a function plus options struct in `internal/deploy`, and its wiring in `internal/cli/commands.go` |
| change a `docker compose` command line | `internal/deploy/composecmd.go`, the only place that builds them |
| support another reverse proxy | a new implementation of `proxy.Proxy` |
