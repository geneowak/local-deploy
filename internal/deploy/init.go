package deploy

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/helper"
	"github.com/geneowak/local-deploy/internal/ui"
)

// InitOptions are the command-line options of `init`.
type InitOptions struct {
	Force    bool // skip the confirmation
	NoHelper bool // do not install the privileged helper (DEPLOY_PRIVILEGE=sudo implies it)
}

// portsLockWait bounds the wait for another site's init on the same host; port
// allocation holds that lock for a moment only.
const portsLockWait = 30 * time.Second

// Init prepares the host for the site. It is idempotent: it installs Docker, the Compose
// plugin, nginx and Certbot if missing, makes DEPLOY_PATH writable for the deploy user,
// installs the privileged helper, optionally configures UFW, then creates the site
// directory, allocates the slot ports, writes state.json and serves the site over HTTP.
// Re-running it is also how a site switches to another app driver, and how the helper
// is upgraded.
func Init(ctx context.Context, d Deps, s Site, opts InitOptions) error {
	con, cfg, h := d.Console, s.Config, d.Host
	if err := Confirm(d, opts.Force, fmt.Sprintf("Set up %s@%s for %s?", cfg.User, cfg.Host, cfg.Domain)); err != nil {
		return err
	}

	con.Stepf("Checking sudo on %s", cfg.Host)
	if _, err := h.RunSudo(ctx, "true"); err != nil {
		return fmt.Errorf("sudo: %w", err)
	}

	// Host-wide steps come first: the reconnect below would drop a held lock's session.
	con.Stepf("Installing Docker Engine and the Compose plugin if missing")
	if err := installDocker(ctx, h, cfg.User); err != nil {
		return err
	}
	con.Stepf("Preparing %s for the %s group", cfg.DeployPath, deployGroup)
	if err := prepareDeployPath(ctx, h, cfg); err != nil {
		return err
	}
	if opts.NoHelper || cfg.Privilege == "sudo" {
		con.Infof("Not installing the helper: deploys use sudo for their root actions")
	} else {
		con.Stepf("Installing the local-deploy helper and its sudoers rule")
		if err := installHelper(ctx, h, cfg.User); err != nil {
			return err
		}
	}
	// New group memberships (docker, local-deploy) apply to new SSH sessions only. The
	// reconnect also makes the client look for the helper again.
	if err := h.Reconnect(ctx); err != nil {
		return fmt.Errorf("reconnect after joining the docker group: %w", err)
	}
	con.Stepf("Installing nginx and Certbot if missing")
	if err := d.Proxy.Install(ctx); err != nil {
		return err
	}
	if cfg.UFW {
		con.Stepf("Enabling UFW (allowing ports %d, 80 and 443)", cfg.Port)
		if err := configureUFW(ctx, h, cfg.Port); err != nil {
			return err
		}
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return err
	}
	defer held.Release()

	existing, err := LoadState(ctx, h, s.dir())
	if err != nil {
		return err
	}
	if existing != nil {
		if err := existing.belongsTo(s); err != nil {
			return err
		}
		if existing.AppType != s.Driver.Name {
			question := fmt.Sprintf("%s was set up as a %s app. Switch it to %s?", cfg.Domain, existing.AppType, s.Driver.Name)
			if err := Confirm(d, opts.Force, question); err != nil {
				return err
			}
		}
	}

	siteDir := s.dir()
	con.Stepf("Creating %s", siteDir)
	// The deploy user owns the site directory (the lock created it). Root is used only to
	// hand the driver's data paths to the container user, never recursively.
	if _, err := h.Run(ctx, fmt.Sprintf("mkdir -p %[1]s/shared %[1]s/data && chmod 0700 %[1]s/shared", quote(siteDir))); err != nil {
		return fmt.Errorf("create site directories: %w", err)
	}
	// The helper acts only on directories with a state.json, so state comes first.
	st, err := saveSiteState(ctx, d, s, existing)
	if err != nil {
		return err
	}
	if err := preparePaths(ctx, h, cfg, hostPaths(s.Driver, composeBindMounts(ctx, s))); err != nil {
		return err
	}
	upstream := st.BluePort
	if p := st.ActivePort(); p > 0 {
		upstream = p
	}
	con.Stepf("Writing the nginx site for %s (upstream port %d)", cfg.Domain, upstream)
	if err := d.Proxy.ApplySite(ctx, s.proxySite(upstream, st.SSLEnabled)); err != nil {
		return err
	}
	con.Successf("Host ready for %s (blue=%d, green=%d)", cfg.Domain, st.BluePort, st.GreenPort)
	return nil
}

// saveSiteState allocates the site's ports and writes its state, keeping the live release
// of an existing site. It holds the host's ports lock, so two sites set up at the same time
// never get the same ports.
func saveSiteState(ctx context.Context, d Deps, s Site, existing *State) (*State, error) {
	cfg, h := s.Config, d.Host
	ports, err := h.Lock(ctx, path.Join(cfg.DeployPath, ".ports.lock"), portsLockWait)
	if err != nil {
		return nil, fmt.Errorf("take the host's ports lock: %w", err)
	}
	defer ports.Release()

	claimed, err := checkPeers(ctx, h, cfg)
	if err != nil {
		return nil, err
	}
	blue, green, err := allocatePorts(ctx, h, cfg, existing, claimed)
	if err != nil {
		return nil, err
	}
	st := &State{Status: StatusInitialized}
	if existing != nil && existing.Status != StatusInitialized { // keep the releases and their slots
		if existing.Status == StatusActive && (blue != existing.BluePort || green != existing.GreenPort) {
			return nil, ui.WithHint(fmt.Errorf("the ports of live site %s cannot change (%d/%d to %d/%d)",
				cfg.Domain, existing.BluePort, existing.GreenPort, blue, green), "keep the current ports, or run `local-deploy destroy` first")
		}
		*st = *existing
	}
	st.AppType, st.WebServer, st.DeployUser = s.Driver.Name, cfg.WebServer, cfg.User
	st.Domain, st.SanitizedDomain = cfg.Domain, cfg.SanitizedDomain
	st.DomainAliases, st.RedirectAliases = cfg.DomainAliases, cfg.RedirectAliases
	st.BluePort, st.GreenPort, st.ContainerPort = blue, green, cfg.ContainerPort
	if err := SaveState(ctx, h, s.dir(), st); err != nil {
		return nil, err
	}
	if existing != nil && (blue != existing.BluePort || green != existing.GreenPort) {
		if keys, _ := CIKeys(ctx, d, s); len(keys) > 0 {
			d.Console.Warnf("The ports of %s changed, and its CI deploy keys can only open tunnels to the old ones: "+
				"run `local-deploy ci rotate` before the next CI deploy.", cfg.Domain)
		}
	}
	return st, nil
}

// deployGroup owns DEPLOY_PATH, so the deploy user creates site directories and lock files
// without root.
const deployGroup = "local-deploy"

// prepareDeployPath creates DEPLOY_PATH for the deploy group and registers it in the
// root-owned list of paths the helper acts on.
func prepareDeployPath(ctx context.Context, h Host, cfg *config.Config) error {
	paths := helper.DeployPathsFile
	script := strings.Join([]string{
		fmt.Sprintf("groupadd -f %[1]s && usermod -aG %[1]s %[2]s && mkdir -p %[3]s && chown root:%[1]s %[3]s && chmod 2775 %[3]s",
			deployGroup, quote(cfg.User), quote(cfg.DeployPath)),
		fmt.Sprintf("mkdir -p %s && touch %s && chmod 0644 %s", path.Dir(paths), paths, paths),
		fmt.Sprintf("{ grep -qxF -- %[1]s %[2]s || printf '%%s\\n' %[1]s >> %[2]s; }", quote(cfg.DeployPath), paths),
	}, " && ")
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("prepare %s: %w", cfg.DeployPath, err)
	}
	return nil
}

// dockerLogRotation is the daemon.json of a Docker that init installs. It keeps the last
// 50 MB of each container's log.
const dockerLogRotation = `{"log-driver": "json-file", "log-opts": {"max-size": "10m", "max-file": "5"}}`

// installDocker installs Docker Engine and the Compose plugin from Docker's apt repository,
// unless both are already there, and adds the deploy user to the docker group. It never
// changes the settings of a Docker that was there before.
func installDocker(ctx context.Context, h Host, user string) error {
	repo := strings.Join([]string{
		". /etc/os-release",
		`case "$ID" in ubuntu|debian) ;; *) echo "local-deploy installs Docker on Ubuntu and Debian only, not $ID" >&2; exit 1;; esac`,
		"apt-get -o Acquire::Retries=3 update -qq",
		"apt-get -o Acquire::Retries=3 install -y -qq ca-certificates curl",
		"install -m 0755 -d /etc/apt/keyrings",
		`curl -fsSL --retry 3 "https://download.docker.com/linux/$ID/gpg" -o /etc/apt/keyrings/docker.asc`,
		"chmod a+r /etc/apt/keyrings/docker.asc",
		`echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.asc] https://download.docker.com/linux/$ID $VERSION_CODENAME stable" > /etc/apt/sources.list.d/docker.list`,
		"apt-get -o Acquire::Retries=3 update -qq",
		// Docker keeps container logs forever by default, which fills the disk in time.
		"mkdir -p /etc/docker",
		"{ [ -e /etc/docker/daemon.json ] || printf '%s\\n' " + quote(dockerLogRotation) + " > /etc/docker/daemon.json; }",
		"apt-get -o Acquire::Retries=3 install -y -qq docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin",
	}, " && ")
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v docker >/dev/null 2>&1 || ! docker compose version >/dev/null 2>&1; then " + repo + "; fi",
		"systemctl enable --now docker",
		"usermod -aG docker " + quote(user),
	}, " && ")
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("install docker: %w", err)
	}
	return nil
}

// installHelper installs the privileged helper, root-owned, and a sudoers rule that lets
// the deploy user run it, and only it, without a password. visudo checks the rule before
// it is put in place.
func installHelper(ctx context.Context, h Host, user string) error {
	dir := path.Dir(helper.Path)
	// sudo ignores sudoers.d files whose names contain a dot.
	rules := "/etc/sudoers.d/local-deploy-" + strings.ReplaceAll(user, ".", "_")
	rule := fmt.Sprintf("%s ALL=(root) NOPASSWD: %s", user, helper.Path)
	script := strings.Join([]string{
		"set -e",
		"mkdir -p " + dir,
		fmt.Sprintf("t=$(mktemp %s/.helper.XXXXXX)", dir),
		fmt.Sprintf("printf '%%s' %s > \"$t\"", quote(helper.Script)),
		`chown root:root "$t"`,
		`chmod 0755 "$t"`,
		fmt.Sprintf(`mv -f "$t" %s`, helper.Path),
		"r=$(mktemp /etc/sudoers.d/.local-deploy.XXXXXX)",
		fmt.Sprintf(`printf '%%s\n' %s > "$r"`, quote(rule)),
		`chmod 0440 "$r"`,
		`if ! visudo -cf "$r" >/dev/null; then rm -f "$r"; echo "visudo rejected the helper's sudoers rule" >&2; exit 1; fi`,
		fmt.Sprintf(`mv -f "$r" %s`, rules),
	}, "\n")
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("install the helper: %w", err)
	}
	return nil
}

// configureUFW enables the firewall for SSH, HTTP and HTTPS. Behind port forwarding, sshd
// listens on another port than sshPort, the one we connect to. Both are allowed, since a
// firewall without the right one would lock everybody out.
func configureUFW(ctx context.Context, h Host, sshPort int) error {
	out, err := h.Run(ctx, `echo "${SSH_CONNECTION##* }"`)
	if err != nil {
		return fmt.Errorf("find the port sshd listens on: %w", err)
	}
	allowSSH := fmt.Sprintf("ufw allow %d/tcp", sshPort)
	if port, err := strconv.Atoi(strings.TrimSpace(out)); err == nil && port != sshPort {
		allowSSH += fmt.Sprintf(" && ufw allow %d/tcp", port)
	}
	script := strings.Join([]string{
		"export DEBIAN_FRONTEND=noninteractive",
		"if ! command -v ufw >/dev/null 2>&1; then apt-get -o Acquire::Retries=3 update -qq && apt-get -o Acquire::Retries=3 install -y -qq ufw; fi",
		allowSSH,
		"ufw allow 80/tcp",
		"ufw allow 443/tcp",
		"ufw --force enable",
	}, " && ")
	if _, err := h.RunSudo(ctx, script); err != nil {
		return fmt.Errorf("configure ufw: %w", err)
	}
	return nil
}

// composeBindMounts returns the bind-mount sources of the project's compose file, so init
// can create SQLite files before the first deploy. A missing or invalid file yields none;
// check and deploy report those errors.
func composeBindMounts(ctx context.Context, s Site) []string {
	if s.Project == "" {
		return nil
	}
	file := filepath.Join(s.Project, filepath.FromSlash(s.Config.ComposeFile))
	if _, err := os.Stat(file); err != nil {
		return nil
	}
	insp, err := compose.ValidateFile(ctx, file, compose.ValidationOptions{
		ProjectName:      s.Config.SanitizedDomain,
		WorkingDir:       s.Project,
		AppEnv:           s.AppEnv,
		AllowPublicPorts: true,
	})
	if err != nil {
		return nil
	}
	return insp.BindMountPaths
}
