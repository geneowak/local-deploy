## What and why

<!-- What this changes, and the problem it solves. Link the issue: "Fixes #123". -->

## How it was tested

<!-- Unit tests, `go test -tags=e2e ./e2e`, or a deploy to a real server (which distribution). -->

## Checklist

- [ ] `gofmt -s -l .`, `go vet ./...`, `go tool staticcheck ./...` and `go test -race ./...` pass.
- [ ] Behaviour changes are in the README or `docs/`, and in `CHANGELOG.md` under *Unreleased*.
- [ ] No env files, hostnames, IPs or secrets in the diff (fixtures use `example.com` and `203.0.113.10`).
- [ ] Commits are in the form `type(area): what changed`.
