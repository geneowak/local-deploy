# Contributing

Thank you for helping. Everyone taking part follows the [Code of Conduct](CODE_OF_CONDUCT.md).

**Only collaborators can open pull requests.** Everyone is welcome to:

- open an [issue](https://github.com/geneowak/local-deploy/issues/new/choose) for a bug, a feature or a
  new driver;
- start a [discussion](https://github.com/geneowak/local-deploy/discussions) for a question or an idea.

## Before you open an issue

- For a bug, open an issue with the command you ran, the output (with `-v`), your OS, and the
  server's distribution and nginx versions. **Remove hostnames, IPs and secrets** from what you paste, and
  never attach an `.env.deploy.*` file.
- For a new feature or driver, describe what you need and how you work around it today. Collaborators open
  one too, to agree on the shape before writing it.
- Security problems: do not open a public issue. Use GitHub's private vulnerability reporting
  ("Security" tab → "Report a vulnerability").

## Development setup

The rest of this page is for collaborators, and for anyone who changes their own copy.

You need Go (the version in `go.mod`) and Docker.

```sh
git clone https://github.com/geneowak/local-deploy
cd local-deploy
go build ./...
go test ./...
```

`docs/architecture.md` explains the packages and how a deploy runs. `docs/writing-a-driver.md`
walks through adding a framework.

## Checks

CI runs these on every pull request. Run them before pushing:

```sh
gofmt -s -l .                  # must print nothing
go vet ./...
go tool staticcheck ./...
go tool actionlint             # the workflows; it runs shellcheck on their scripts when installed
go tool govulncheck ./...
go test -race -cover ./...
go test -tags=nginx -run 'TestNginxSyntax|TestHelperAsRoot' ./internal/...   # needs Docker
```

The end-to-end test runs the real binary against a real host: by default a container booting
systemd, where `init` installs Docker, nginx and the helper. It takes about ten minutes and needs a
Docker that can run privileged containers (Docker Desktop, OrbStack, Colima or Linux):

```sh
go test -tags=e2e -timeout 40m -v ./e2e                      # Ubuntu 24.04
E2E_BASE=debian:12 go test -tags=e2e -timeout 40m -v ./e2e   # or ubuntu:22.04
E2E_KEEP=1 go test -tags=e2e -timeout 40m -v ./e2e           # keep the container if it fails
```

`action.yml` (the GitHub Action), `templates/gitlab/deploy.yml` (the GitLab CI template) and
`Dockerfile.release` (the container image) are tested by the *Action self-test* workflow, which
deploys a site through the Action with a key from `ci setup`. Locally, `go test .` checks that they
parse and agree with the workflows `ci setup` generates.

CI runs it on the `ubuntu-22.04` and `ubuntu-24.04` runners, with the runner itself as the host.
See the comment at the top of `e2e/e2e_test.go` for running it against another host.

Generated files have `-update` flags. Re-run them after an intended change and review the diff:

```sh
go test ./internal/config -run TestReadmeSettingsTable -update   # README settings table
go test ./internal/compose -run TestTransform_Golden -update     # generated compose files
go test ./internal/cli -run TestHelp_Golden -update              # help text
go test ./internal/cli -run TestReadmeExitCodes -update          # README exit codes
```

Fuzz targets live next to the parsers. Run one for a while when you change a parser:

```sh
go test ./internal/config -run '^$' -fuzz FuzzEnvRoundTrip -fuzztime 1m
go test ./internal/driver -run '^$' -fuzz FuzzParseDockerfileArgs -fuzztime 1m
```

## Code style

- Follow [Effective Go](https://go.dev/doc/effective_go) and
  [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments). Prefer plain code over clever code.
- Respect the import rules in `architecture_test.go`. If a change needs a new import edge, explain why
  in the pull request.
- Error strings are lower case, without a trailing period, and say what failed. When the user can do
  something about it, wrap the error with `ui.WithHint` instead of adding instructions to the message.
- Comments explain why, not what.
- Tests use `t.Context()`, table-driven cases, and the fakes in `internal/deploy/fakes_test.go`. Test the
  outcome, such as "the live release still serves after a failed deploy", not exact command strings.
- Never print secret values or app env values. Settings marked `Secret` in
  `internal/config/settings.go` must never reach output; env merges report key names only.

## Commits and pull requests

- Keep one logical change per commit, with a message in the form `type(area): what changed`, for
  example `fix(drivers): create Laravel's SQLite directory`. The type is `feat`, `fix`, `docs`,
  `refactor`, `test`, `build`, `ci` or `chore`; release notes are grouped by it.
- Update the README and docs in the same pull request when behaviour changes, and add a line to
  `CHANGELOG.md` under *Unreleased* for anything a user would notice.
- Every pull request must pass CI.

## Env files

Do not commit `.env.deploy.*` files, not even in tests. Test fixtures use documentation values
(`203.0.113.10`, `example.com`) and are named `*.example`, or are written to `t.TempDir()`.

## License

By contributing, you agree that your contributions are licensed under the [Apache License 2.0](LICENSE).
