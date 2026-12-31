# Changelog

All notable changes to `local-deploy` are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). Before v1, a minor release (v0.2.0) may change
settings or behaviour; its entry says how to upgrade.

## [Unreleased]

### Added

- Releases are immutable from the next one on: once published, their files and tag cannot change.

## [0.1.0-beta.3] - 2026-12-31

### Changed

- The GitHub Action is named *local-deploy over SSH*, for the GitHub Marketplace. Workflows stay as they
  are: `uses: geneowak/local-deploy@<version>` does not depend on the name.

## [0.1.0-beta.2] - 2026-12-31

Deploys from CI protect their secrets better.

### Added

- `ci setup --apply` warns when it creates a GitHub Environment, because a new one has no rules and any
  branch can use its secrets.
- A guide to [protecting your CI secrets](docs/ci.md#protecting-your-secrets): what each GitHub plan can
  enforce, which repository settings to change, and what to do when a key leaks.

### Changed

- GitHub Actions logs show `***` instead of the server's address. The logs of a public repository are
  public.
- The GitHub workflows that `ci setup` writes pin their actions to commits, and `actions/checkout` no
  longer leaves its token in the checkout. To get this in an existing project, commit your workflow, run
  `ci rotate --write-workflow --apply` with the `--secret-scope` you use, and review the diff.

## [0.1.0-beta.1] - 2026-12-30

The first beta of v0.1.0.

### Added

- Zero-downtime blue/green deploys of a Docker Compose app to one server over SSH: the image is
  built locally, shipped (`docker save` stream, or a resumable file with `DEPLOY_TRANSFER_MODE=file`),
  started in the idle slot, health-checked, and only then switched to in nginx. A failed
  release is undone and the live one keeps serving. A deploy that is cut off is repaired by the
  next one.
- Databases and other backing services are never replaced by a deploy unless it is asked to with
  `--recreate-backing`. Workers move to each release, with time to finish their jobs.
- Commands: `drivers`, `setup`, `init`, `check`, `deploy`, `status`, `logs`, `rollback`, `ssl`,
  `destroy`, `cleanup`, `version`, `upgrade`, and the optional `ci setup`, `ci rotate`, `ci list` and
  `ci revoke`.
- App drivers `laravel`, `spa`, `hugo`, `go` and `generic`, with scaffolds whose containers run as
  non-root users on port 8080, nginx templates, build-arg prefixes and rollback rules. Laravel
  runs migrations once per release, before the new container starts.
- Settings in `.env.deploy.<env>` files (`DEPLOY_*`), refused when git tracks them or the
  image build could include them. The app's runtime env goes to the server's `shared/.env`
  (mode 0600), merged over what was there; `DEPLOY_ENV_UNSET` removes keys.
- The site's nginx files are written from the templates on every deploy.
- Several sites on one server, each with its own directory, loopback ports and lock. A
  catch-all server block answers names that no site serves.
- Let's Encrypt certificates through Certbot's webroot, renewed automatically, also behind a proxy
  that redirects to HTTPS. `ssl` and `deploy --setup-ssl` rewrite the site's nginx files first.
- Least privilege on the server: after `init`, deploys need no sudo password. A root-owned
  helper performs their few root actions and validates every argument (`DEPLOY_PRIVILEGE`).
- SSH: host keys always verified (pinned in CI with `DEPLOY_SSH_KNOWN_HOSTS`), keys only,
  `ssh-agent`, `~/.ssh/config` for `DEPLOY_HOST`, and one `ProxyJump` hop.
- Traceable releases: images are tagged `<time>-<commit>`, and `status` shows where the live
  release came from and the last deploys, rollbacks and destroys (`history.jsonl`).
- Deploys from CI, optional: CI rules (`--allow-ci`, `--confirm-domain`), stable exit codes,
  `--output json`, GitHub log groups, annotations and job summaries, GitLab sections, and build
  cache flags. `ci setup` creates a deploy key restricted to one site's ports, and can store
  the secrets with `gh` or `glab` and write the workflow.
- A GitHub Action (`uses: geneowak/local-deploy@v0.1.0-beta.1`), a GitLab CI template, and the image
  `ghcr.io/geneowak/local-deploy` for both architectures.
- Releases for Linux and macOS on amd64 and arm64, with checksums, SBOMs, a keyless cosign
  signature, and build provenance attestations. The Action verifies the signature before it
  runs a download.
- `local-deploy upgrade` replaces the binary with the newest version or a given one, and a notice says
  when there is one (`LOCAL_DEPLOY_NO_UPDATE_CHECK=1` turns it off). Nothing installs by itself. A beta is offered newer
  betas too.
- Supported servers: Ubuntu 22.04 and 24.04, Debian 12; tested end to end on each.

[Unreleased]: https://github.com/geneowak/local-deploy/compare/v0.1.0-beta.3...HEAD
[0.1.0-beta.3]: https://github.com/geneowak/local-deploy/compare/v0.1.0-beta.2...v0.1.0-beta.3
[0.1.0-beta.2]: https://github.com/geneowak/local-deploy/compare/v0.1.0-beta.1...v0.1.0-beta.2
[0.1.0-beta.1]: https://github.com/geneowak/local-deploy/releases/tag/v0.1.0-beta.1
