# What local-deploy puts on the server

Every file `local-deploy` creates or changes on the server, who owns it and which command
writes it. The examples use the defaults: `DEPLOY_PATH=/opt/deployments`, deploy user `deploy`,
and the site `example.com`, whose directory name is `example_com` (dots become `_`).

## Host-wide

Written by `init`, with full sudo. Nothing here is specific to one site.

| Path | Owner, mode | What |
| :--- | :--- | :--- |
| Docker Engine, the Compose plugin | packages | From Docker's apt repository, if missing. `DEPLOY_USER` joins the `docker` group. |
| `/etc/docker/daemon.json` | root, 0644 | Only if `init` installs Docker and the file does not exist: rotates container logs (5 files of 10 MB each). |
| nginx, Certbot | packages | From the distribution, if missing. |
| `/etc/nginx/sites-enabled/default` | | Removed, so the catch-all below answers unknown names. |
| `/etc/nginx/conf.d/00-local-deploy.conf` | root, 0644 | Shared settings: the WebSocket `map` (`$local_deploy_connection_upgrade`), and a catch-all `default_server` on ports 80 and 443 that closes connections for unknown host names (444). |
| `/etc/nginx/local-deploy/default.{crt,key}` | root, key 0600 | A self-signed certificate (`CN=local-deploy-default`) used only by the catch-all on port 443. |
| `/var/www/html/.well-known/acme-challenge/` | root | Certbot's webroot for HTTP challenges, served by every site on port 80. |
| `/usr/local/libexec/local-deploy/helper` | root, 0755 | The [helper](../README.md#root-access-on-the-server) script, embedded in the binary. Commands use it only when the protocol version it reports matches theirs; otherwise `DEPLOY_PRIVILEGE=auto` falls back to sudo and `helper` fails. Skipped with `init --no-helper` or `DEPLOY_PRIVILEGE=sudo`. |
| `/etc/sudoers.d/local-deploy-<user>` | root, 0440 | `deploy ALL=(root) NOPASSWD: /usr/local/libexec/local-deploy/helper`, checked with `visudo -cf` before it is installed. Dots in the user name become `_`, since sudo skips such files. |
| `/etc/local-deploy/deploy-paths` | root, 0644 | One `DEPLOY_PATH` per line. The helper acts only on sites under these. |
| `/opt/deployments/` | root:local-deploy, 2775 | The sites' parent directory. The `local-deploy` group, which `DEPLOY_USER` joins, lets it create sites without root. |
| `/opt/deployments/.ports.lock` | deploy | Lock taken while a site's ports are allocated, so two sites never get the same pair. |
| `/opt/deployments/.authorized_keys.lock` | deploy | Lock taken while a `ci` command edits `authorized_keys`. |
| UFW rules | | Only with `DEPLOY_UFW=true` (the default): allow `DEPLOY_PORT`, the port sshd listens on if that differs (port forwarding), 80 and 443, then enable UFW. |

## Per site: `/opt/deployments/example_com/`

Owned by the deploy user. `init` creates it; `deploy` fills it.

| Path | What |
| :--- | :--- |
| `state.json` | The site's state: driver, domain, blue/green ports, the live and previous slot and image, where each release came from, the TLS flag. Written atomically; the write is the moment a release becomes live. |
| `history.jsonl` | One line per deploy, rollback and destroy: time, image, commit, ref, CI run and actor. `status` shows the last five. |
| `docker-compose.yml` | The compose file the server runs: your `docker-compose.deploy.yml` with `app` split into `app-blue` and `app-green`, each published on `127.0.0.1:<port>`. |
| `shared/.env` | The app's runtime env, mode 0600 in `shared/` (0700): your env file's non-`DEPLOY_*` keys merged over what was there. `DEPLOY_*` settings and credentials are never written here. |
| `data/` | Your bind-mounted data, such as `data/storage` (Laravel) or SQLite files. The driver's paths are created with the owner and mode it declares, without a recursive `chown`. |
| `.deploy.lock` | The site lock: one command changes the site at a time. Released when the command ends, or 2 minutes after its connection falls silent. |
| `shared/.env.next`, `docker-compose.yml.next`, `docker-compose.release.yml` | Only during a deploy: the next release's files. They replace the live ones after the commit, and are removed if the deploy fails. |
| `.tmp-image.tar.gz` | Only during a deploy with `DEPLOY_TRANSFER_MODE=file`: the image upload, resumable. |

Docker objects: the compose project is named after the site (`example_com`), so Compose names its
containers `example_com-app-blue-1` and so on, and its network and volumes `example_com_…`. Images are tagged `example_com-app:<time>-<commit>`; the
last `DEPLOY_KEEP_RELEASES` stay for rollbacks.

## Per site: nginx and certificates

Installed by the helper (or the same script through `sudo`), validated with `nginx -t` and
restored if that fails.

| Path | What |
| :--- | :--- |
| `/etc/nginx/conf.d/example_com-upstream.conf` | The upstream: `127.0.0.1:<live slot's port>`. Switching it is the zero-downtime cutover. |
| `/etc/nginx/sites-available/example_com.conf` | The server blocks, from the driver's templates or your `DEPLOY_NGINX_TEMPLATE_DIR`. Every deploy writes it again, so edits on the server are lost. |
| `/etc/nginx/sites-enabled/example_com.conf` | A symlink to the file above. |
| `/etc/letsencrypt/live/example.com/` | The certificate, from `ssl`. Certbot renews it and reloads nginx afterwards. |

## Per CI key: `~deploy/.ssh/authorized_keys`

`ci setup` and `ci rotate` add one line per key; `ci revoke` removes it. Other lines stay as they are.

```text
restrict,port-forwarding,permitopen="127.0.0.1:8080",permitopen="127.0.0.1:8081" ssh-ed25519 AAAA… local-deploy-ci:example.com:2026-12-22
```

## Removing it all

- One site: `local-deploy destroy` takes it offline (containers, network, images and nginx files go;
  data, volumes, `shared/.env`, the state and the certificate stay). Then `local-deploy cleanup`
  deletes those too, and the site directory.
- The host-wide parts stay, since other sites may use them. To remove the helper:
  `sudo rm /usr/local/libexec/local-deploy/helper /etc/sudoers.d/local-deploy-<user>`. The shared
  nginx files are `/etc/nginx/conf.d/00-local-deploy.conf` and `/etc/nginx/local-deploy/`.
