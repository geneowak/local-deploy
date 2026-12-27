# Architecture

`local-deploy` is one Go binary. It reads a project's `.env.deploy.<env>` file, builds the app's
image with the local Docker, sends it to one server over SSH, and runs it there with Docker Compose
behind the server's nginx. Nothing runs on the server between deploys.

This page is the map for contributors: what each package does, which packages may import which,
and what a deploy does step by step.

## Packages

| Package | Responsibility |
| :--- | :--- |
| `main` | Sets up signal handling and exits with the code `cli.App.Main` returns. |
| `internal/cli` | Cobra wiring. Parses flags, loads the config, enforces the CI rules, connects over SSH, builds `deploy.Deps` and calls one `deploy` function per command. Prints `error:` and `hint:` lines and maps error kinds (`deploy.ErrPreflight`, …) to exit codes. |
| `internal/deploy` | The engine: `Init`, `Check`, `Deploy`, `Status`, `Logs`, `Rollback`, `SSL`, `Destroy`, `Cleanup`, and the server side of the `ci` commands (`CIReady`, `InstallCIKey`, `CIKeys`, `RevokeCIKeys`). Talks to the server only through the `Host`, `Proxy` and `Docker` interfaces. |
| `internal/ci` | CI deploys without any I/O: restricted deploy keys and `authorized_keys` editing, the CI config, the secrets per provider and scope with their `gh`/`glab` commands, and the workflow templates. The cli runs `gh` and `glab`; `deploy` writes `authorized_keys`. |
| `internal/config` | Env-file parsing (isolated from the process env), the table of `DEPLOY_*` settings, env-file safety checks, the `~/.ssh/config` entry for `DEPLOY_HOST`, and the merge into the server's `shared/.env`. |
| `internal/driver` | The driver API: a `Driver` is data (defaults, rollback policy, build-arg prefixes, paths, templates, scaffold) plus a few pure hooks. Standard library only. |
| `internal/driver/drivertest` | The conformance suite every driver passes. |
| `internal/drivers` | `Builtin`, the list of compiled-in drivers, and one package per driver. |
| `internal/compose` | Validates the project's `docker-compose.deploy.yml` and turns it into the server-side file with `app-blue` and `app-green`. Bytes in, bytes out. |
| `internal/proxy` | The `Proxy` seam and its nginx implementation: renders templates, hands the site files to the helper, switches the upstream, runs Certbot. |
| `internal/remote` | The SSH client: key and agent auth, an optional jump host, host-key checking, sudo over stdin, the privileged helper's transport (`Privileged`), file read/write, the site lock, the host platform. |
| `internal/helper` | `helper.sh`, the embedded shell script that performs every root action of a deploy (nginx files, `data/` paths, certificate info), with its argument validation. |
| `internal/docker` | The local Docker CLI: daemon check, build, image export, and the build-context guard that keeps env files out of images. |
| `internal/setup` | Writes a driver's scaffold into a project and adds the `.gitignore` rules for env files. |
| `internal/selfupdate` | Finds newer versions of `local-deploy` and replaces the running binary: with `go install`, or with a release archive checked by `verify`. The cli decides when to check and prints the notice. |
| `internal/ui` | The terminal: progress output, prompts, transfer progress, errors with hints. Everything goes to stderr, so stdout carries only command output (`status`, `logs`, the `--output json` result). In CI it folds steps into GitHub groups or GitLab sections. |

## Import rules

`architecture_test.go` enforces these rules on every `go test ./...` run:

```text
cli ─► deploy ─► {ci, compose, proxy, docker, driver, config, helper, ui}
cli ─► {remote, selfupdate, setup}  (only cli connects; deploy sees a Host interface)
setup ─► {config, driver, ui}
ci ─► config
remote, proxy ─► helper           (the script and its action names)
drivers/<x> ─► driver             (a driver imports nothing else from internal/)
driver ─► standard library only
helper, docker, compose, config, selfupdate, ui ─► no other internal package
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
       lock       flock on the site directory: one operation per site at a time. The
                  client must keep sending lines, so a vanished one loses it in 2 minutes
       repair     if nginx serves the slot that state.json calls idle (a deploy was cut
                  off between cutover and commit), move traffic back to the recorded one
       build      docker build for the server's platform (uname -m), tagged <site>-app:<time>-<commit>
       transfer   docker save | ssh docker load, or a file upload that reconnects, takes
                  the lock again and resumes when the connection drops
       stage      merge the env into shared/.env.next; write docker-compose.yml.next
                  (the next live file) and docker-compose.release.yml (the same
                  services, loading shared/.env.next, for this release's containers);
                  create data/ paths
       backing    start backing services that are not running (--recreate-backing
                  recreates changed ones), and wait until they run and are healthy
       release    run DEPLOY_RELEASE_CMD once in a one-off container of the new image
       start      start the new image in the idle slot (blue or green), poll its health
                  path, failing at once if the container stops or keeps restarting,
                  then run DEPLOY_POST_START_CMD in it
       cutover    write the nginx site with its upstream at the new slot, reload nginx
       commit     state.json, written atomically, records the new slot: the point
                  of no return
       follow-up  rename the .next files over shared/.env and docker-compose.yml,
                  move sidecars to the new image, one at a time (--no-deps: only
                  --recreate-backing may touch a database), remove dropped ones, stop the
                  old slot (kept for rollback when the driver allows it), prune old images,
                  --setup-ssl
```

If a step up to `commit` fails, `abort` moves traffic back, removes the new slot and the staged
files, and the live release keeps serving with its files and `state.json` unchanged. A failed
cutover may still have taken effect, because the connection can drop after it, so `abort` always
moves traffic back once the cutover began, and keeps the new slot if it cannot. If the lock was lost,
`abort` touches nothing, since another operation may be running. The release command is not undone, so migrations must work with the live release.
`Rollback` commits in the same way.
Follow-up failures do not undo the release: `Deploy` returns `ErrFollowUp`, with a hint listing a
command to retry each failed step. The tests in `internal/deploy` check this with scripted failures.

## On the server

```text
/opt/deployments/<site>/        DEPLOY_PATH/<domain with dots replaced by underscores>
├── .deploy.lock                held while a command runs
├── state.json                  slots, ports, live and previous image, and how each was deployed
├── history.jsonl               one line per deploy, rollback and destroy (append-only)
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

Host-wide, `init` installs:

```text
/etc/nginx/conf.d/00-local-deploy.conf          WebSocket map and catch-all default servers (444)
/etc/nginx/local-deploy/default.{crt,key}       self-signed certificate of the HTTPS catch-all
/etc/local-deploy/deploy-paths                  the DEPLOY_PATHs the helper acts on (root-owned)
/usr/local/libexec/local-deploy/helper          the helper (helper mode), root:root 0755
/etc/sudoers.d/local-deploy-<user>              <user> ALL=(root) NOPASSWD: <the helper>
```

[server-layout.md](server-layout.md) lists every path with its owner, mode and the command that
writes it.

## Root actions

Commands reach root in two ways. `RunSudo` runs any command with full sudo; only `init`, `ssl` and
`cleanup` use it. Everything else calls `Host.Privileged(action, args, stdin)`, which runs one action
of `internal/helper/helper.sh`:

- in `helper` mode, as the installed file through `sudo -n`, allowed by its sudoers rule;
- in `sudo` mode, as `sudo -S -k sh -c '<script>' helper <action> <args>`. The password is the first
  line on stdin and any payload follows; `-k` makes sudo read the password line even when it has
  cached credentials, so the password never reaches the script.

Both modes run the same script, so its validation applies to both. `nginx-apply` reads the files as
base64 lines on stdin into a root-owned temporary directory; nothing is staged where the deploy
user could change it. `internal/helper` tests the script under `sh` and `dash` with stub commands,
and `-tags=nginx` runs it as root against a real nginx.

## Outside the Go packages

| Path | What | Checked by |
| :--- | :--- | :--- |
| `action.yml` | The GitHub Action: downloads a release, verifies its signature and checksum, runs `local-deploy`. | `integrations_test.go`, `.github/workflows/action-self-test.yml` |
| `templates/gitlab/deploy.yml` | The GitLab CI template, run in the release image. | `integrations_test.go` |
| `Dockerfile.release` | The release image: the binary with the Docker CLI, buildx and git. | the self-test's image job |
| `.goreleaser.yaml`, `.github/workflows/release.yml` | Release archives, checksums, SBOMs, signatures and the multi-arch image, on `v*` tags. The archive and image names are a contract with `action.yml` and the workflows `ci setup` writes. | `goreleaser check`, a snapshot release |
| `e2e/` | End-to-end tests against a real server in a container (`-tags=e2e`): deploys under load, interrupted deploys, certificates from a test CA, two sites, a restart of Docker and nginx. Also run in CI with the runner as the server. | `.github/workflows/ci.yml` |

## Where to change things

| To… | Look in |
| :--- | :--- |
| add a framework | `internal/drivers/<name>/` and `drivers.Builtin`; see [writing-a-driver.md](writing-a-driver.md) |
| add a `DEPLOY_*` setting | the `settings` table in `internal/config/settings.go`, then `go test ./internal/config -run TestReadmeSettingsTable -update` |
| add a command | a function plus options struct in `internal/deploy`, and its wiring in `internal/cli/commands.go` |
| change a `docker compose` command line | `internal/deploy/composecmd.go`, the only place that builds them |
| support another reverse proxy | a new implementation of `proxy.Proxy` |
| change release artifacts | `.goreleaser.yaml`, keeping the names `action.yml` downloads; try it with `go run github.com/goreleaser/goreleaser/v2@v2.20.6 release --snapshot --clean --skip=sign,sbom` |
