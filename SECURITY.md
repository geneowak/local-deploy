# Security

## Reporting a vulnerability

Please report vulnerabilities privately, through GitHub's **Report a vulnerability** button on the
repository's Security tab, not in a public issue. Include the version (`local-deploy version`),
what an attacker needs, and the steps to reproduce. Fixes go into a new release, and the advisory
credits you unless you prefer otherwise.

Only the latest release gets security fixes before v1.

## What local-deploy protects, and what it does not

`local-deploy` runs on your machine or a CI runner and connects to your server over SSH as one
deploy user. These are the guarantees and their limits.

**Connections**

- SSH host keys are verified, always. Locally an unknown host is trusted only after you confirm its
  fingerprint, and a changed key is refused. In CI the key must be pinned
  (`DEPLOY_SSH_KNOWN_HOSTS`); there is no trust on first use and no `ssh-keyscan`.
- Logins use keys only. Passwords are never sent to `sshd`.

**Secrets**

- Credential settings (`DEPLOY_SSH_KEY`, `DEPLOY_SSH_KEY_PASSPHRASE`, `DEPLOY_SUDO_PASSWORD`) are
  never printed or logged, and never put in a command line. The sudo password reaches `sudo` on
  stdin only.
- Env files are refused when git tracks them or would pick them up, and a warning names readable
  ones (`chmod 600`). A build refuses to start unless `.dockerignore` keeps them out of the image.
- `DEPLOY_*` settings are never written to the server's `shared/.env`. That file holds the app's
  runtime env, mode `0600`.

**The server**

- **The deploy user is root-equivalent.** It is in the `docker` group, and anyone who can start
  containers can become root on the host. Treat its SSH keys, and anything that holds them (your
  machine, CI secrets), like root credentials.
- Full sudo is used only by `init`, `ssl` and `cleanup`. Other commands run a small set of root
  actions through an embedded helper script that validates every argument. That script acts only
  on sites under a registered `DEPLOY_PATH` and refuses symlinks. In `helper` mode it runs through
  a sudoers rule for that one file, so no sudo password is stored anywhere. In `sudo` mode it runs
  with the deploy user's sudo password.
- Neither mode is a sandbox. They limit accidents and keep root passwords out of CI; they do not
  stop someone who controls the deploy user.
- Sites on one server are isolated by directory, container names, ports and nginx files, not by Unix
  users. A per-site user and rootless Docker are post-v1 topics.

**CI**

- `ci setup` creates a deploy key restricted in `authorized_keys`: no terminal, no agent or X11
  forwarding, and tunnels only to the site's two health ports. It can still run commands as the deploy
  user, which deploys need. So the restriction limits where the key reaches, not what it can do.
- `sudo` mode in CI stores a full root credential in CI secrets. Prefer `helper` mode.
- Suffixed GitHub repository secrets are readable by anyone with write access to the repository.
  [docs/ci.md](docs/ci.md#option-2-suffixed-repository-secrets) explains the trade-off.
- A GitHub Environment protects its secrets only once it has rules. `ci setup --apply` creates it without
  any, and says so.
- GitHub Actions logs show `***` instead of the server's address. The logs of a public repository are
  public.
- The workflows that `ci setup` writes pin their actions to commits and use a read-only token.

**Releases**

- Releases after v0.1.0-beta.3 are immutable: GitHub refuses to change their files or move their tag.
  `gh release verify <version> --repo geneowak/local-deploy` checks GitHub's attestation of one.
- Release archives come with `checksums.txt`, and the GitHub Action verifies the archive against it
  before running it. Signed checksums (cosign) and an SBOM are part of the release process.
- `local-deploy upgrade` checks a release download against `checksums.txt`, but not the signature. That
  catches a damaged download, not a tampered release. To verify the signature, install by hand as the
  [README](README.md#install) shows.
- Nothing is upgraded without `local-deploy upgrade`. To show a notice, `local-deploy` asks GitHub for
  the newest version at most once a day; the request names no host, project or installed version.
  `LOCAL_DEPLOY_NO_UPDATE_CHECK=1` turns it off.

## Hardening checklist

- Use a dedicated deploy user whose keys and password are used nowhere else.
- Disable SSH password logins on the server (`PasswordAuthentication no`).
- Use `helper` mode, which is the default after `init`.
- In CI, use GitHub Environments limited to your deploy branch or tags, with required reviewers where
  your plan has them, or GitLab protected variables and protected tags.
- Pin every GitHub Action to a commit, make the workflow token read-only, and give few people and apps
  write access. [Protecting your secrets](docs/ci.md#protecting-your-secrets) has the whole checklist.
- Run `local-deploy ci rotate` when someone with access to the CI secrets leaves.
