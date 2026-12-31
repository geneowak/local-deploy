# Writing a driver

A driver teaches `local-deploy` about one kind of app: which port it listens on, which user it
runs as, where it is healthy, which env keys become build args, whether rolling back is safe, and
the starter files `setup` writes. A driver is mostly data. It never runs commands on the server:
the engine does that, so a driver is easy to review.

Before writing one, check whether the `generic` driver plus a few `DEPLOY_*` settings already
deploys your app. A dedicated driver is worth it when it adds safer defaults, a good scaffold, or a
framework rule (for example Laravel's `APP_KEY` rotation).

Only collaborators can open pull requests. If you are not one, request the driver with an
[issue](https://github.com/geneowak/local-deploy/issues/new/choose), or follow this guide in your own copy.

This guide builds a `django` driver as the example.

## 1. Copy the generic driver

```sh
cp -r internal/drivers/generic internal/drivers/django
```

You now have:

```text
internal/drivers/django/
├── driver.go          the Driver value
├── driver_test.go     runs the conformance suite
├── nginx/             upstream.conf.tmpl, site_http.conf.tmpl, site_ssl.conf.tmpl
└── scaffold/          Dockerfile, .dockerignore, docker-compose.deploy.yml, .env.deploy.example
```

Rename the package to `django` in both Go files, and register the driver in
`internal/drivers/drivers.go`, keeping `Builtin` sorted by name:

```go
var Builtin = []*driver.Driver{&django.Driver, &generic.Driver, &golang.Driver, &hugo.Driver, &laravel.Driver, &spa.Driver}
```

Add `"drivers/django": {"driver"}` to the `layers` table in `architecture_test.go`, and
`"drivers/django"` to the list allowed for `"drivers"`.

## 2. Fill in the Driver

```go
// Package django is the driver for Django applications served by gunicorn.
package django

import (
	"embed"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

//go:embed nginx/*.tmpl
var templates embed.FS

//go:embed all:scaffold
var scaffold embed.FS

// Driver deploys Django applications.
var Driver = driver.Driver{
	Name:        "django",
	Description: "Django application (gunicorn, non-root runtime)",
	Defaults: driver.Defaults{
		ContainerPort:     8080,
		ContainerUID:      10001,
		ContainerGID:      10001,
		HealthPath:        "/healthz",
		ClientMaxBodySize: "20m",
		StopGracePeriod:   30 * time.Second,
	},
	Rollback: driver.RollbackPolicy{
		Mode:   driver.RollbackGuarded,
		Reason: "Django migrations may not be reversible",
	},
	RequiredEnv: []string{"DJANGO_SECRET_KEY", "DJANGO_ALLOWED_HOSTS"},
	Paths: []driver.Path{
		{Rel: "data/media", Kind: driver.Dir, Mode: 0o775},
	},
	Templates: driver.MustSub(templates, "nginx"),
	Scaffold:  driver.MustSub(scaffold, "scaffold"),
	Hooks:     driver.Hooks{Validate: validate},
}
```

What each field means:

| Field | Meaning |
| :--- | :--- |
| `Name` | The `DEPLOY_APP` value and the `setup <app>` argument. Lower case letters, digits and `-`. |
| `Description` | One line, shown by `local-deploy drivers`. |
| `Defaults` | Values used when the env file leaves the matching `DEPLOY_*` setting unset. The UID and GID must match the scaffold Dockerfile's `USER`, and must not be 0. `ReleaseCommand` runs once per release before the new slot starts, typically migrations (`DEPLOY_RELEASE_CMD`); do not run migrations in the container's entrypoint, where every slot and sidecar would run them. |
| `Rollback` | `RollbackAllowed` for stateless apps; `RollbackGuarded` when releases may migrate a database (users opt in with `DEPLOY_DISABLE_ROLLBACK=false` and `--force`); `RollbackForbidden` when going back is never safe. `Reason` is required unless allowed, and is shown when a rollback is blocked. |
| `BuildArgPrefixes` | Env keys starting with these become `--build-arg`s, for example `VITE_`. Each such key needs an `ARG` in the Dockerfile, or the deploy stops. Build args end up in the image, so never use a prefix that could hold secrets. |
| `RequiredEnv` | Runtime keys that must be set and non-empty, in the env file or already in the server's `shared/.env`. |
| `Paths` | Files and directories created under the site's `data/` before the app starts, owned by the container user. The privileged helper creates them one component at a time and refuses symlinks. Ownership is not recursive: list each directory the app writes into. |
| `Templates` | The three nginx templates. Users can override any of them in `.deploy/nginx/`. |
| `Scaffold` | The files `setup` writes into a project. |
| `Hooks` | Optional functions, below. |

## 3. Hooks, only if needed

Hooks are plain functions. They get narrow inputs and must not touch the network or the server.

```go
// validate rejects settings that are unsafe in production.
func validate(env map[string]string) (warnings []string, err error) {
	if strings.EqualFold(env["DJANGO_DEBUG"], "true") {
		return nil, errors.New("DJANGO_DEBUG=true exposes stack traces and settings: set it to false")
	}
	return nil, nil
}
```

| Hook | Use it to… | Example |
| :--- | :--- | :--- |
| `Validate(env)` | reject or warn about runtime env values | Laravel requires a valid `APP_KEY` |
| `ExtraBuildArgs(ctx, in)` | compute build args the Dockerfile declares; may read the project directory | Go sets `COMMIT_SHA` from git |
| `MergeEnv(previous, merged)` | adjust the server's env during the merge; must not delete keys | Laravel keeps a rotated `APP_KEY` in `APP_PREVIOUS_KEYS` |

## 4. The scaffold

`setup django` copies these files into a project. They are a starting point the user edits, so
explain choices in comments.

- **`Dockerfile`**: builds the production image. The final stage needs a numeric non-root
  `USER` matching `ContainerUID:ContainerGID`, must listen on `ContainerPort` on all interfaces,
  and must answer `HealthPath` with 200 once ready. Start the app with `CMD`, or with an `ENTRYPOINT`
  script that runs its arguments (`exec "$@"`): the release command and sidecars pass their own command.
  With a plain `ENTRYPOINT ["/app/server"]`, the release command would start the server and never end.
- **`.dockerignore`**: must exclude `.env`, `.env.*` and `.env.deploy*`. Otherwise `COPY . .` puts
  server credentials into the image. `local-deploy` refuses to build when it would.
- **`docker-compose.deploy.yml`**: the `app` service (built from the Dockerfile), plus any
  backing services (`image: postgres:16`, with a `healthcheck`, which deploys wait for) and sidecars (`image: ${APP_IMAGE}`, the app image with
  another command). Bind mounts must stay inside `./data/`. Backing services must not publish
  public ports.
- **`.env.deploy.example`**: placeholders only, with `DEPLOY_APP=django`. Use documentation values
  such as `203.0.113.10` and `example.com`. Every key matching a `BuildArgPrefixes` entry needs an
  `ARG` in the Dockerfile.

## 5. The nginx templates

The templates are Go `text/template` files rendered with `missingkey=error`. They receive:

| Field | Value |
| :--- | :--- |
| `.Domain` | `DEPLOY_DOMAIN`, e.g. `example.com` |
| `.SanitizedDomain` | the site name, e.g. `example_com`; use it to name the upstream |
| `.DomainAliases` | `DEPLOY_DOMAIN_ALIASES` as a list |
| `.RedirectAliases` | whether aliases redirect to `.Domain` |
| `.ServerNames` | the names the app is served on |
| `.AliasServerNames` | all aliases, space separated |
| `.ActivePort` | the live slot's port on 127.0.0.1 (upstream template only) |
| `.ClientMaxBodySize` | e.g. `20m` |

- `upstream.conf.tmpl` defines `upstream {{.SanitizedDomain}}-backend` pointing at `127.0.0.1:{{.ActivePort}}`.
  Deploys rewrite only this file to switch traffic.
- For WebSockets, set `proxy_set_header Connection $local_deploy_connection_upgrade;`. `init` defines this
  variable once per host, because nginx rejects a variable defined twice.
- `site_http.conf.tmpl` is the HTTP server. It must keep the `/.well-known/acme-challenge/` location
  (served from `/var/www/html`) so Certbot can issue certificates with `--webroot`. The port 80 server in
  `site_ssl.conf.tmpl` needs it too, and so do its HTTPS servers: a CDN that redirects HTTP to
  HTTPS sends renewals there.
- `site_ssl.conf.tmpl` is used once a certificate exists, at `/etc/letsencrypt/live/{{.Domain}}/`.

The templates must work on nginx 1.18 (Ubuntu 22.04) through current nginx. For example, use
`listen 443 ssl http2;` rather than `http2 on;`, which needs nginx 1.25.1.

Start from the `generic` templates and change only what the framework needs. The `laravel`
templates add PHP-friendly timeouts. The `spa` templates add security headers.

## 6. Test

`driver_test.go` needs one line:

```go
func TestDriver(t *testing.T) { drivertest.Run(t, &django.Driver) }
```

`drivertest.Run` checks the name, defaults, rollback reason and paths. It renders every template in
every variant (HTTP, HTTPS, aliases, redirects). It also checks the scaffold: non-root `USER`,
`ARG`s for build-arg keys, a `.dockerignore` that keeps env files out, a compose file that passes the
validator, and an example env file that loads. Add your own tests for hooks.

Then run:

```sh
go test ./...
go test -tags=nginx -run TestNginxSyntax ./internal/drivers   # needs Docker: nginx -t on 1.18, 1.24, stable
go test ./internal/compose -run TestTransform_Golden -update   # records the generated compose file; review it
```

Finally deploy a real app with the driver to a test server (`local-deploy setup django`, then
`init`, `deploy`, `status`, and `rollback` if allowed), and describe that in your pull request.
