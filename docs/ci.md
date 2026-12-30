# Deploying from CI

Deploying from GitHub Actions or GitLab CI is optional. `local-deploy` is built for deploys from
your machine, and nothing here changes them. CI runs the same `deploy` command, with the same
zero-downtime release. What CI adds is secrets, a deploy key that can only reach one site, and rules
for running without a person at the keyboard.

- [How it fits together](#how-it-fits-together)
- [Before you start](#before-you-start)
- [`ci setup`](#ci-setup)
- [GitHub Actions](#github-actions)
- [GitLab CI](#gitlab-ci)
- [Protecting your secrets](#protecting-your-secrets)
- [Rotating and revoking keys](#rotating-and-revoking-keys)
- [Env files and secrets](#env-files-and-secrets)
- [Choosing a privilege mode](#choosing-a-privilege-mode)
- [Network access](#network-access)
- [Builds on CI runners](#builds-on-ci-runners)
- [CI rules, exit codes and JSON output](#ci-rules-exit-codes-and-json-output)
- [Troubleshooting](#troubleshooting)
- [Security model](#security-model)

## How it fits together

```text
YOUR MACHINE, once per site                          CI, every release
────────────────────────────                         ─────────────────
local-deploy init -e production    full sudo:        checkout
                                   Docker, nginx,    install a pinned local-deploy
                                   the helper        local-deploy deploy --config <CI config> --force
local-deploy deploy -e production  the server's        with DEPLOY_SSH_KEY and DEPLOY_SSH_KNOWN_HOSTS
                                   shared/.env now     (and DEPLOY_SUDO_PASSWORD in sudo mode)
                                   holds the app's
                                   runtime secrets
local-deploy ci setup -e production --provider github
                                   a deploy key restricted to this site,
                                   the secrets to store, a workflow file
```

Commands that need full sudo or a decision about the server (`init`, `ssl`, `cleanup` and the `ci`
commands) stay on your machine; in CI they refuse to run unless you pass `--allow-ci`. `deploy`,
`rollback`, `status`, `logs` and `check` are made for CI.

## Before you start

1. `init` and a first `deploy` ran from your machine, so the server has Docker, nginx, the
   [helper](../README.md#root-access-on-the-server) and the site's runtime env in `shared/.env`.
2. Your env file (`.env.deploy.production`) is not committed (see
   [Env files and secrets](#env-files-and-secrets)).
3. The CI runner can reach the server over SSH (see [Network access](#network-access)).
4. For `--apply`: the [`gh`](https://cli.github.com) or [`glab`](https://gitlab.com/gitlab-org/cli)
   CLI, logged in, run from the repository.

## `ci setup`

```sh
local-deploy ci setup -e production --provider github --write-workflow
local-deploy ci setup -e production --provider gitlab --write-workflow --apply
```

It works in these steps:

1. **Checks** that a release is live and that privileged actions work in the mode CI will use
   (`--privilege helper|sudo`, default `DEPLOY_PRIVILEGE`).
2. **Builds the CI config.** This is the env file reduced to the `DEPLOY_*` settings and the
   variables the image build reads (build args), without credentials. Runtime variables such as
   `APP_KEY` stay out of it, because CI deploys reuse the server's `shared/.env`; `--full` keeps them
   (model B below). A `DEPLOY_HOST` alias from `~/.ssh/config` is replaced by the address it resolves
   to, since a runner has no `~/.ssh/config`. It shows the key names it keeps and leaves out, and asks
   before going on (`--force` skips the question).
3. **Creates a deploy key.** This is a new ed25519 key, added to the deploy user's
   `~/.ssh/authorized_keys` as:

   ```text
   restrict,port-forwarding,permitopen="127.0.0.1:8080",permitopen="127.0.0.1:8081" ssh-ed25519 AAAA… local-deploy-ci:example.com:2026-12-22
   ```

   The key can run commands, as every deploy needs, and open tunnels only to the site's two health
   ports. It gets no terminal, no agent or X11 forwarding, and no other tunnels. The private key exists
   only in memory: it is printed once, or stored with `--apply`, and never written to disk.
4. **Pins the host key.** The `known_hosts` line comes from the SSH session `ci setup` itself
   verified against your `~/.ssh/known_hosts`. It never comes from a fresh `ssh-keyscan`, which would
   trust whichever host answers.
5. **Prints the secrets**, or with `--apply` stores them with `gh secret set` / `glab variable set`
   after asking. Values go to those commands on stdin, never in their arguments. If you store GitLab
   variables by hand, turn off *Expand variable reference*, or GitLab changes every value with a `$`.

| Secret | Holds |
| :--- | :--- |
| `DEPLOY_CONFIG` | The CI config |
| `DEPLOY_SSH_KEY` (GitLab: `DEPLOY_SSH_KEY_FILE`) | The deploy key |
| `DEPLOY_SSH_KNOWN_HOSTS` (GitLab: `DEPLOY_SSH_KNOWN_HOSTS_FILE`) | The host key pin |
| `DEPLOY_SUDO_PASSWORD` | Only with `DEPLOY_PRIVILEGE=sudo` and a sudo password |

With `--write-workflow` it writes one file per environment: `.github/workflows/deploy-<env>.yml` or
`.gitlab/deploy-<env>.yml`. It pins the file to the `local-deploy` version you run. Edit the file
freely. Running `ci setup` again replaces it, so commit before you do.

`-o json` prints the outcome as JSON, secret values included (unless `--apply` stored them). Treat
that output as a secret.

## GitHub Actions

GitHub offers two places for the secrets. `--secret-scope` picks one, and `local-deploy` itself
reads the same names either way: only the workflow's mapping differs.

| Scope | Secrets | Available on |
| :--- | :--- | :--- |
| `environment` | `DEPLOY_CONFIG`, `DEPLOY_SSH_KEY`, … inside a GitHub Environment named after the environment | public repositories; private ones on Pro, Team or Enterprise |
| `repository` | Repository secrets with a suffix: `DEPLOY_CONFIG_PRODUCTION`, `DEPLOY_SSH_KEY_PRODUCTION`, … | every plan, including GitHub Free private repositories |

`auto`, the default, asks `gh` about the repository. It picks `environment` for public repositories,
and for private ones that already have the environment. Otherwise it picks `repository` and says why.
With `--apply` and `environment`, a missing environment is created **without any rules**, so
[limit it to your branch or tags](#1-choose-where-the-secrets-live) next. An existing one keeps its
reviewers and branch rules.

Give `ci rotate` the same `--secret-scope` as `ci setup`. With `auto`, a repository that became public
since then gets its new key in an environment, while its workflow still reads the old repository secret.

### Option 1: Environment secrets

This is the workflow `ci setup -e production --provider github --secret-scope environment --write-workflow`
writes:

```yaml
name: Deploy production

on:
  push:
    tags: ["v*"]
  workflow_dispatch:

permissions:
  contents: read

jobs:
  deploy:
    runs-on: ubuntu-24.04 # ubuntu-24.04-arm for an arm64 server
    environment: production
    # One deploy of production at a time; a newer run waits instead of cancelling a running one.
    concurrency:
      group: deploy-production
      cancel-in-progress: false
    steps:
      # Actions are pinned to commits, because a version tag can be moved to other code.
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - uses: geneowak/local-deploy@<commit of the release> # v0.1.0-beta.1
        with:
          version: v0.1.0-beta.1
          config: ${{ secrets.DEPLOY_CONFIG }}
          args: deploy --force
        env:
          DEPLOY_SSH_KEY: ${{ secrets.DEPLOY_SSH_KEY }}
          DEPLOY_SSH_KNOWN_HOSTS: ${{ secrets.DEPLOY_SSH_KNOWN_HOSTS }}
          # Only for DEPLOY_PRIVILEGE=sudo:
          # DEPLOY_SUDO_PASSWORD: ${{ secrets.DEPLOY_SUDO_PASSWORD }}
```

An environment named `production` or `prod` deploys on version tags, any other on pushes to `main`.
The environment protects the secrets only once you give it rules: see
[Protecting your secrets](#protecting-your-secrets).

### Option 2: Suffixed repository secrets

This is for private repositories on GitHub Free. The job maps the suffixed secrets to the names
`local-deploy` reads:

```yaml
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
        with:
          persist-credentials: false
      - uses: geneowak/local-deploy@<commit of the release> # v0.1.0-beta.1
        with:
          version: v0.1.0-beta.1
          config: ${{ secrets.DEPLOY_CONFIG_PRODUCTION }}
          args: deploy --force
        env:
          DEPLOY_SSH_KEY: ${{ secrets.DEPLOY_SSH_KEY_PRODUCTION }}
          DEPLOY_SSH_KNOWN_HOSTS: ${{ secrets.DEPLOY_SSH_KNOWN_HOSTS_PRODUCTION }}
```

Know what this gives up. `ci setup` prints these caveats whenever it picks this scope:

- **No per-environment isolation.** Every repository secret reaches any workflow run that a user
  with write access starts, on any branch. Such a user can read the production credentials by
  pushing a workflow that prints them. Pull requests from forks get no secrets, so outside
  contributors cannot.
- **No approval gate and no branch or tag restriction.** The workflow's `on:` and `if:` conditions
  express intent; GitHub does not enforce them for secrets. A manual `workflow_dispatch` trigger for
  production guards against accidents, not against a malicious collaborator.
- **Mitigations:** use the `helper` privilege mode, so no sudo password is stored. The CI key can
  already reach only this site's health ports. Grant write access only to people you would trust
  with production, and run `ci rotate` when someone leaves.
- **When to switch:** once more than a small, trusted team has write access, use Environments (a
  public repository or a paid plan), or GitLab's protected, environment-scoped variables.

The checklist in [Protecting your secrets](#protecting-your-secrets) matters most with this option.

### The Action

`uses: geneowak/local-deploy@<version>` installs `local-deploy` and, with `args`, runs it.

| Input | Meaning |
| :--- | :--- |
| `version` | The release to install, such as `v0.1.0`. Required. `latest` works but is not reproducible. |
| `config` | The CI config's content. The Action writes it to a file only the job's user can read, in `$RUNNER_TEMP` outside the checkout, passes it as `--config`, and deletes it afterwards. |
| `args` | The command line, such as `deploy --force` or `rollback --force`. Split on spaces and line breaks; quotes are not interpreted. Empty: install only. |
| `working-directory` | The project directory, default `.`. |
| `verify-signature` | Default `true`: check `checksums.txt` against its keyless cosign signature from this repository's release workflow, before trusting it. |

The Action verifies the release's signed `checksums.txt`, then the archive against it, before
running anything.
Inputs reach its scripts through environment variables only, never through `${{ }}` expressions in
shell code.

A job summary is added for each command: the outcome, the live release and its commit, the duration,
and any warnings. Each step is a collapsible log group, and warnings and the error are annotations.
The log shows `***` instead of the server's address.

## GitLab CI

`ci setup --provider gitlab` stores the secrets as CI/CD variables scoped to the environment
(available on GitLab Free):

- `DEPLOY_CONFIG`, `DEPLOY_SSH_KEY_FILE` and `DEPLOY_SSH_KNOWN_HOSTS_FILE` are **File** variables:
  the job sees a path to a file holding the value, which is what `--config` and the `_FILE` settings
  expect. A multi-line key cannot be masked, which is why it is a File variable. A masked
  alternative is `DEPLOY_SSH_KEY` holding the base64-encoded key.
- `DEPLOY_SUDO_PASSWORD`, in sudo mode only, is masked.
- All are **protected**: only pipelines on protected branches and tags get them. Protect your
  release tags (`v*`) and the default branch.

`--write-workflow` writes `.gitlab/deploy-<env>.yml`; include it from `.gitlab-ci.yml`:

```yaml
include:
  - local: .gitlab/deploy-production.yml
```

```yaml
deploy-production:
  stage: deploy
  image: ghcr.io/geneowak/local-deploy:v0.1.0-beta.1
  # The build runs in Docker-in-Docker, over TLS.
  services:
    - docker:29-dind
  variables:
    DOCKER_HOST: tcp://docker:2376
    DOCKER_TLS_CERTDIR: "/certs"
    DOCKER_TLS_VERIFY: "1"
    DOCKER_CERT_PATH: "/certs/client"
  environment: production
  # One deploy of production at a time.
  resource_group: production
  rules:
    - if: $CI_COMMIT_TAG
      when: manual
  script:
    - local-deploy deploy --config "$DEPLOY_CONFIG" --force
```

Instead of a generated file, you can include the template from this repository, pinned to a release:

```yaml
include:
  - remote: https://raw.githubusercontent.com/geneowak/local-deploy/v0.1.0-beta.1/templates/gitlab/deploy.yml
    inputs:
      environment: production
      version: v0.1.0-beta.1
      # args: deploy --force   (the default)
```

It defines the same job, `deploy-<environment>`, running on protected refs. Redefine `rules:` under
that name to narrow it. A CI/CD Catalog component will follow once the project has a gitlab.com
mirror.

The image `ghcr.io/geneowak/local-deploy` contains `local-deploy`, the Docker CLI with buildx, and
git. It needs a runner that allows the privileged `docker:dind` service; a shell runner with Docker
works too, with the binary installed from a release. Protected environments with approvals are a
paid GitLab feature. On Free, rely on protected variables and protected tags.

## Protecting your secrets

Whoever gets the deploy key can run containers on your server, which is as good as root. Protect it
like a root password. `local-deploy` already keeps the app's runtime secrets and the sudo password out of
CI, restricts the key, pins the server's host key, and writes workflows with a read-only token and
pinned actions. The rest is up to your repository's settings.

### 1. Choose where the secrets live

On GitHub, use an environment whenever your plan has them:

| Repository | Use | Rules GitHub can enforce |
| :--- | :--- | :--- |
| Public, any plan | `environment` | Which branches and tags, and a reviewer's approval |
| Private, on Pro or Team | `environment` | Which branches and tags |
| Private, on Enterprise | `environment` | Which branches and tags, and a reviewer's approval |
| Private, on Free | `repository` | None: every branch can read them |

A new environment has no rules, so any branch can use its secrets. Under **Settings → Environments**,
open it and:

1. Under **Deployment branches and tags**, choose **Selected branches and tags**. Add `main`, or the tag
   pattern `v*` for a workflow that deploys from tags.
2. For production, tick **Required reviewers** if your plan has it. If you deploy alone, add yourself and
   leave **Prevent self-review** off. Each deployment then waits for your click.
3. Turn off **Allow administrators to bypass configured protection rules**, if your plan shows it.

On GitHub Free, making a public repository private turns its environments off, and deploys lose their
secrets. Run `ci rotate --secret-scope repository --apply` and change the workflow to
[option 2](#option-2-suffixed-repository-secrets) before you do.

On GitLab, every plan has protected variables scoped to an environment, which is what `ci setup` makes.
Protect the default branch and the `v*` tags, or no pipeline gets them.

### 2. Secure the repository

These matter on every plan, and most of all with repository secrets:

- **Give write access to few people and apps.** With repository secrets, anyone with write access can
  read the production key. That includes GitHub Apps and bots that may change workflows. Turn on
  two-factor authentication for your account, and require it in your organization.
- **Protect the branch and tags you deploy from.** Add a ruleset that blocks force pushes and deletions,
  and requires your checks to pass. Limit who can create `v*` tags if they deploy to production. GitHub
  Free has rulesets only for public repositories.
- **Pin every action to a commit.** Someone who takes over an action can move its version tag to code
  that steals secrets. Once every `uses:` line has a full commit ID, turn on **Settings → Actions →
  General → Require actions to be pinned to a full-length commit SHA**.
- **Make the workflow token read-only** on the same page, under **Workflow permissions**. Jobs that need
  more ask for it with `permissions:`.
- **Review updates of actions by hand,** and don't take new versions on their first day. Bad releases
  are often found within days. In `.github/dependabot.yml`:

  ```yaml
  version: 2
  updates:
    - package-ecosystem: github-actions
      directory: /
      schedule:
        interval: weekly
      cooldown:
        default-days: 7
  ```

  Dependabot updates the commit and the comment of `geneowak/local-deploy`, but not the `version:` input
  below it. Change that line yourself.
- **Keep the deploy job small.** Every step in it runs on the machine that holds the key. Run
  `npm install`, tests and linters in another job, and let the deploy job wait for it with `needs:`.
- **Never check out a pull request's code in a `pull_request_target` or `workflow_run` workflow.** Those
  run with your secrets, also for pull requests from forks. `pull_request` is safe: forks get no secrets.
- **Turn on secret scanning and push protection** under **Settings → Advanced Security**, where your
  plan has them. They stop a key that someone commits by accident.

### 3. Know what your logs show

Everyone can read the logs of a public repository. They show the domain, the image, the commit and the
names of your settings, but never values of secrets.

- **GitHub:** `local-deploy` tells GitHub to show `***` instead of the server's address, because with it
  people can go around a proxy such as Cloudflare. Versions up to v0.1.0-beta.1 don't do this. With
  those, add this step before the Action, with the name of your own secret:

  ```yaml
  - name: Hide the server's address in the logs
    env:
      DEPLOY_CONFIG: ${{ secrets.DEPLOY_CONFIG }}
    run: |
      host=$(sed -n 's/^DEPLOY_HOST=//p' <<< "$DEPLOY_CONFIG" | tr -d "\"'")
      echo "::add-mask::${host:?DEPLOY_HOST is missing in the config}"
  ```

- **GitLab** only hides values of masked variables. Add one that holds the address, under any name that
  doesn't start with `DEPLOY_`. In a public project, you can also clear **Settings → CI/CD → General
  pipelines → Project-based pipeline visibility**, so that only members see the logs.
- **Before you make a private repository public,** look through its old logs, and delete those that show
  too much. They become public too.
- **A hidden address isn't a locked door.** If a proxy guards the site, let the server's firewall accept
  ports 80 and 443 only from that proxy.

### 4. When a key may have leaked

1. Run `local-deploy ci revoke -e production --all` from your machine. The key stops working at once.
2. Check the server for containers, users and `authorized_keys` lines you don't know. Whoever had the key
   could read the site's `shared/.env`, so replace the secrets in it too.
3. Fix the cause, then run `ci setup` again for a new key.

## Rotating and revoking keys

```sh
local-deploy ci list -e production                 # the site's CI keys: date, fingerprint, restrictions
local-deploy ci rotate -e production --provider github --apply
local-deploy ci revoke -e production 2026-12-22    # the keys created that day
local-deploy ci revoke -e production --all
```

`ci rotate` installs a new key and removes the site's older CI keys in one write, then prints or
stores the secrets like `ci setup`. Pipelines fail until they have the new key, so use `--apply` or
update the secret at once. Rotate when someone with access to the secrets leaves, and when `init`
warns that the site's ports changed: the key's tunnels name the old ports.

Every `ci` command edits only lines with this site's `local-deploy-ci:` comment; your own keys stay
as they are.

## Env files and secrets

**Never commit an env file.** It names your server, user, paths, ports and domains, and often holds
secrets. `local-deploy` refuses a tracked env file, and one that git would pick up (see
[the README](../README.md#never-commit-env-files)). In CI the env file arrives as a secret and becomes
a private temporary file outside the checkout.

There are two ways to provide the app's runtime secrets:

- **Model A (default): runtime secrets stay on the server.** The first deploy from your machine
  wrote them to the server's `shared/.env`. CI deploys merge the CI config over it, so `APP_KEY` and
  friends are never stored in CI. To change one, deploy from your machine with the new value; to
  remove one, add it to `DEPLOY_ENV_UNSET`.
- **Model B: the whole env file is the secret.** `ci setup --full` keeps every variable in
  `DEPLOY_CONFIG`, so CI can change runtime secrets too, at the cost of storing them in CI.

Credentials are never part of `DEPLOY_CONFIG`; they are separate secrets that the workflow passes as
environment variables. `DEPLOY_USER` stays in the config. Teams that treat it as a secret can remove
it from the config and set it as a CI secret instead.

## Choosing a privilege mode

A deploy needs root for a few small actions: installing the site's nginx files, reloading nginx,
preparing data paths, and reading the certificate.

| | `helper` (default once `init` installed it) | `sudo` |
| :--- | :--- | :--- |
| Set up by | `init`: a root-owned script and a sudoers rule for that script only | nothing |
| CI needs | no sudo secret | `DEPLOY_SUDO_PASSWORD`, unless sudo is passwordless |
| Root in CI | none: only the helper's validated actions | a full root credential in CI secrets |
| Best for | least privilege | teams that prefer the familiar user plus sudo password |

`DEPLOY_PRIVILEGE=helper|sudo|auto` picks the mode. `ci setup --privilege sudo` writes
`DEPLOY_PRIVILEGE=sudo` into the CI config. It takes the password from `DEPLOY_SUDO_PASSWORD` or a
hidden prompt, checks it against the server, and makes it a secret. `init --no-helper` skips
installing the helper.

In `sudo` mode, use protected environments and branches, a deploy user whose password is used
nowhere else, and a new password whenever CI maintainers change.

## Network access

The runner connects to the server's SSH port. GitHub-hosted and GitLab.com runners come from large,
changing address ranges, so pick one of these:

- **Key-only SSH on a public port, plus fail2ban.** This is the simplest. Disable password logins
  (`PasswordAuthentication no`); `local-deploy` only ever uses keys.
- **Allow only the runners' addresses.** GitHub publishes them at `https://api.github.com/meta`
  (`actions`), but the ranges are broad and change, so this adds little.
- **A self-hosted runner** in the server's network, or on the server itself.
- **A VPN step** before the deploy, such as Tailscale's GitHub Action or WireGuard, with `DEPLOY_HOST`
  set to the private address.

`ci setup` refuses a `ProxyJump` host from `~/.ssh/config`: CI deploys connect directly.

## Builds on CI runners

The image is built on the runner, for the server's architecture, and sent over SSH. No registry is
involved.

- **Architecture.** On an `amd64` runner, building for an `arm64` server runs under QEMU emulation,
  often 5 to 20 times slower; `check` and `deploy` warn about it. Use GitHub's `ubuntu-24.04-arm`
  runner (the generated workflow does when the server is arm64), a GitLab arm64 runner, or
  `docker/setup-qemu-action` if you must emulate.
- **Build cache.** A fresh runner starts with an empty cache. `deploy --cache-from <source>
  --cache-to <destination>` pass a cache to `docker build`. On GitHub, add
  `docker/setup-buildx-action` before the deploy, then:

  ```yaml
  args: deploy --force --cache-from type=gha --cache-to type=gha,mode=max
  ```

  On GitLab, `type=local,src=.buildx-cache` and `type=local,dest=.buildx-cache` with a `cache:` entry
  for `.buildx-cache` do the same.

### Hugo themes and git history

By default, CI checks out neither git submodules nor the full history. A Hugo site whose theme is a
submodule needs the first, and one with `enableGitInfo = true` the second, or its pages get wrong dates.
On GitHub, change the checkout step of the workflow:

```yaml
- uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1
  with:
    persist-credentials: false
    submodules: recursive
    fetch-depth: 0 # only for enableGitInfo
```

On GitLab, add these to the job's `variables:`:

```yaml
GIT_SUBMODULE_STRATEGY: recursive
GIT_DEPTH: "0" # only for enableGitInfo
```

## CI rules, exit codes and JSON output

In CI (`CI`, `GITHUB_ACTIONS` or `GITLAB_CI` set to `true`) nothing prompts, and:

- `init`, `ssl` and the `ci` commands refuse to run without `--allow-ci`.
- `destroy` and `cleanup` need `--confirm-domain=<domain>`; `cleanup` also needs
  `DEPLOY_ALLOW_CI_CLEANUP=true` in the config.
- The host key must be pinned with `DEPLOY_SSH_KNOWN_HOSTS` or `DEPLOY_SSH_KNOWN_HOSTS_FILE`.
- `--lock-timeout` defaults to 10 minutes, so a deploy waits for a running one. Use the workflow's
  `concurrency` (GitHub) or `resource_group` (GitLab) as well, so runs queue before they start.

The exit codes are stable; see the [table in the README](../README.md#commands). In short: 3 means
another operation held the lock, 4 a pre-flight check failed with nothing changed, 5 the release
failed and was undone, 6 the release is live but a later step needs a retry, and 7 a rule refused
the command.

`-o json` prints one result object on stdout when the command ends; progress stays on stderr:

```json
{
  "command": "deploy",
  "ok": true,
  "exit_code": 0,
  "domain": "example.com",
  "release": {
    "slot": "green",
    "image": "example_com-app:20261222-101500-1a2b3c4",
    "previous_image": "example_com-app:20261221-090000-9f8e7d6",
    "commit": "1a2b3c4d…",
    "ref": "v1.4.0",
    "ci_provider": "github",
    "ci_run_url": "https://github.com/acme/shop/actions/runs/123",
    "actor": "alice",
    "deployed_at": "2026-12-22T10:15:00Z"
  },
  "warnings": [],
  "duration_ms": 48211
}
```

Every release records where it came from (commit, ref, CI run, actor) in `state.json` and the site's
history; `local-deploy status` shows the last five.

## Troubleshooting

| Symptom | Cause and fix |
| :--- | :--- |
| `in CI the server's host key must be pinned` | `DEPLOY_SSH_KNOWN_HOSTS` is not set in the job. Map the secret in the workflow's `env:`. |
| `ssh host key for … has changed` | The server's host key differs from the pin. If you rebuilt the server, check its new key, replace it in `~/.ssh/known_hosts` on your machine (`ssh-keygen -R <host>`, then connect once), and run `ci rotate`. Otherwise stop: someone may be intercepting the connection. |
| `ssh host … is not in DEPLOY_SSH_KNOWN_HOSTS` | The pin is for another address or port. Run `ci rotate`, which pins the address the CI config uses. |
| `unable to authenticate` | The key was rotated or revoked, or the secret is truncated. `ci list` shows the installed keys. |
| exit code 3, lock | Another deploy of the site is running. Raise `--lock-timeout`, and add `concurrency`/`resource_group`. |
| `helper … run local-deploy init to install or upgrade it` | The server's helper is older than this `local-deploy`. Run `init` from your machine after upgrading. |
| `sudo requires a password` | `DEPLOY_PRIVILEGE=sudo` without `DEPLOY_SUDO_PASSWORD`. Add the secret, or switch to `helper`. |
| Health checks cannot connect, only from CI | The CI key's tunnels name the site's old ports (`init` warned about it): run `ci rotate`. |
| `Hugo built no home page` | The theme is a git submodule that the job did not check out; see [Hugo themes and git history](#hugo-themes-and-git-history). |
| A slow build with a QEMU warning | The runner's architecture differs from the server's; see [Builds on CI runners](#builds-on-ci-runners). |
| `… apps need these keys, in the env file or the server's shared/.env` | Model A: the server's `shared/.env` lacks a key the app needs. Deploy once from your machine with it, or use `--full`. |

## Security model

Be clear about what this protects against and what it does not.

- **The deploy user is root-equivalent.** It is in the `docker` group, and anyone who can run
  containers can become root on the host. Neither privilege mode is a sandbox against a malicious CI
  job; whoever controls the pipeline controls the server.
- **The CI key limits reach, not power.** It cannot open a terminal, forward an agent or tunnel
  anywhere but the site's health ports. It can still run commands as the deploy user, which deploys
  need.
- **`helper` mode** keeps a root password out of CI, and confines accidental damage to one site's
  files.
- **`sudo` mode** stores a full root credential in CI. Use protected environments and branches, a
  password used nowhere else, and change it when CI maintainers change.
- **Secrets are only as safe as their scope.** Prefer GitHub Environments with reviewers, or GitLab
  protected variables. With suffixed repository secrets, everyone with write access can read them. See
  [Protecting your secrets](#protecting-your-secrets).
- **Host keys are pinned, never learned in CI.** A pipeline that cannot verify the server stops.

Stronger isolation, such as rootless Docker or a Unix user per site, is planned after v1. To report
a vulnerability, see [SECURITY.md](../SECURITY.md).
