// Package drivertest is the conformance suite every driver must pass, in the spirit of
// testing/fstest. A driver's whole test can be:
//
//	func TestDriver(t *testing.T) { drivertest.Run(t, &Driver) }
//
// Run checks the driver's data (name, defaults, rollback policy, paths), renders its nginx
// templates in every supported variant, and validates its scaffold: the Dockerfile runs as
// a non-root user, can run other commands and declares an ARG for every build-time key in
// the example env file, the .dockerignore keeps env files out of the build context, the
// compose file passes local-deploy's validator, and the example env file loads cleanly.
package drivertest

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/proxy"
)

// ScaffoldFiles are the files every driver's Scaffold must contain.
var ScaffoldFiles = []string{"Dockerfile", ".dockerignore", "docker-compose.deploy.yml", ".env.deploy.example"}

var (
	nameRegex     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	entrypoint    = regexp.MustCompile(`(?mi)^\s*ENTRYPOINT\b`)
	bodySizeRegex = regexp.MustCompile(`^[1-9][0-9]*[kKmMgG]?$`)
)

// Run runs the conformance suite against d.
func Run(t *testing.T, d *driver.Driver) {
	t.Helper()
	t.Run("Metadata", func(t *testing.T) { checkMetadata(t, d) })
	t.Run("Defaults", func(t *testing.T) { checkDefaults(t, d.Defaults) })
	t.Run("Paths", func(t *testing.T) { checkPaths(t, d.Paths) })
	t.Run("Templates", func(t *testing.T) { checkTemplates(t, d) })
	t.Run("Scaffold", func(t *testing.T) { checkScaffold(t, d) })
}

func checkMetadata(t testing.TB, d *driver.Driver) {
	if !nameRegex.MatchString(d.Name) {
		t.Errorf("Name %q must match %s", d.Name, nameRegex)
	}
	if strings.TrimSpace(d.Description) == "" {
		t.Error("Description is empty")
	}
	switch d.Rollback.Mode {
	case driver.RollbackAllowed:
	case driver.RollbackGuarded, driver.RollbackForbidden:
		if strings.TrimSpace(d.Rollback.Reason) == "" {
			t.Errorf("Rollback.Reason is required for %s rollback", d.Rollback.Mode)
		}
	default:
		t.Errorf("unknown Rollback.Mode %v", d.Rollback.Mode)
	}
	for _, p := range d.BuildArgPrefixes {
		if p == "" || p != strings.ToUpper(p) || !strings.HasSuffix(p, "_") {
			t.Errorf("BuildArgPrefixes entry %q must be upper case and end in _", p)
		}
		if strings.HasPrefix(p, config.DeployEnvPrefix) {
			t.Errorf("BuildArgPrefixes entry %q overlaps the reserved DEPLOY_ prefix", p)
		}
	}
	for _, k := range d.RequiredEnv {
		if strings.HasPrefix(k, config.DeployEnvPrefix) {
			t.Errorf("RequiredEnv entry %q is a DEPLOY_ setting, not runtime env", k)
		}
	}
}

func checkDefaults(t testing.TB, def driver.Defaults) {
	if def.ContainerPort < 1 || def.ContainerPort > 65535 {
		t.Errorf("ContainerPort %d is out of range", def.ContainerPort)
	}
	if def.ContainerUID <= 0 || def.ContainerGID <= 0 {
		t.Errorf("ContainerUID/GID %d/%d must be a non-root user and group", def.ContainerUID, def.ContainerGID)
	}
	if !strings.HasPrefix(def.HealthPath, "/") {
		t.Errorf("HealthPath %q must start with /", def.HealthPath)
	}
	if !bodySizeRegex.MatchString(def.ClientMaxBodySize) {
		t.Errorf("ClientMaxBodySize %q is not an nginx size such as 20m", def.ClientMaxBodySize)
	}
	if def.StopGracePeriod <= 0 {
		t.Errorf("StopGracePeriod %v must be positive", def.StopGracePeriod)
	}
}

func checkPaths(t testing.TB, paths []driver.Path) {
	seen := map[string]bool{}
	for _, p := range paths {
		if err := p.Validate(); err != nil {
			t.Error(err)
		}
		if seen[p.Rel] {
			t.Errorf("path %q is listed twice", p.Rel)
		}
		seen[p.Rel] = true
	}
}

func checkTemplates(t testing.TB, d *driver.Driver) {
	if d.Templates == nil {
		t.Fatal("Templates is nil")
	}
	for _, name := range proxy.Templates {
		if _, err := fs.Stat(d.Templates, name); err != nil {
			t.Errorf("missing template %s: %v", name, err)
		}
	}
	variants := map[string]proxy.Site{
		"no aliases":           {},
		"redirected aliases":   {Aliases: []string{"www.example.com", "example.net"}, RedirectAliases: true},
		"served aliases":       {Aliases: []string{"www.example.com"}},
		"hyphenated site name": {Domain: "my-app.example.com", Name: "my-app_example_com"},
	}
	for name, site := range variants {
		if site.Domain == "" {
			site.Domain, site.Name = "example.com", "example_com"
		}
		site.Port, site.ClientMaxBodySize, site.Templates = 8081, d.Defaults.ClientMaxBodySize, d.Templates
		for _, tls := range []bool{false, true} {
			site.TLS = tls
			files, err := proxy.Render(site)
			if err != nil {
				t.Errorf("%s (tls=%v): %v", name, tls, err)
				continue
			}
			if !strings.Contains(files.Upstream, "127.0.0.1:8081") {
				t.Errorf("%s: upstream does not point at 127.0.0.1:<port>:\n%s", name, files.Upstream)
			}
			servers := strings.Count(files.Site, "server {")
			if n := strings.Count(files.Site, "location ^~ /.well-known/acme-challenge/"); n != servers {
				t.Errorf("%s (tls=%v): %d of %d servers answer the ACME challenge", name, tls, n, servers)
			}
			if !strings.Contains(files.Site, site.Domain) {
				t.Errorf("%s (tls=%v): site file does not mention %s", name, tls, site.Domain)
			}
			for _, alias := range site.Aliases {
				if !strings.Contains(files.Site, alias) {
					t.Errorf("%s (tls=%v): site file does not mention alias %s", name, tls, alias)
				}
			}
		}
	}
}

func checkScaffold(t testing.TB, d *driver.Driver) {
	if d.Scaffold == nil {
		t.Fatal("Scaffold is nil")
	}
	files := map[string][]byte{}
	for _, name := range ScaffoldFiles {
		data, err := fs.ReadFile(d.Scaffold, name)
		if err != nil {
			t.Errorf("scaffold is missing %s: %v", name, err)
			continue
		}
		files[name] = data
	}
	if t.Failed() {
		return
	}

	dockerfile := string(files["Dockerfile"])
	if err := nonRootUser(dockerfile, d.Defaults); err != nil {
		t.Errorf("Dockerfile: %v", err)
	}
	if entrypoint.MatchString(dockerfile) && !runsArguments(t, d.Scaffold) {
		t.Error("Dockerfile: DEPLOY_RELEASE_CMD and sidecars pass their own command, so use CMD, or an ENTRYPOINT script with exec \"$@\"")
	}

	checkDockerignore(t, d.Scaffold)

	values, err := config.ParseEnvBytes(files[".env.deploy.example"])
	if err != nil {
		t.Fatalf(".env.deploy.example: %v", err)
	}
	if values["DEPLOY_APP"] != d.Name {
		t.Errorf(".env.deploy.example sets DEPLOY_APP=%q, want %q", values["DEPLOY_APP"], d.Name)
	}
	cfg, appEnv, err := config.Parse(values, config.Options{
		Defaults: func(string) (config.Defaults, error) {
			return config.Defaults{ContainerPort: d.Defaults.ContainerPort}, nil
		},
		LookupEnv: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatalf(".env.deploy.example: %v", err)
	}
	for _, key := range config.SecretKeys() {
		if strings.TrimSpace(values[key]) != "" {
			t.Errorf(".env.deploy.example must not set the credential %s", key)
		}
	}
	if _, _, err := d.BuildArgs(t.Context(), t.TempDir(), appEnv, cfg.BuildArgs, dockerfile); err != nil {
		t.Errorf("build args from .env.deploy.example: %v", err)
	}

	if _, err := compose.ValidateBytes(t.Context(), files["docker-compose.deploy.yml"], compose.ValidationOptions{
		ProjectName: "drivertest", WorkingDir: t.TempDir(), AppEnv: appEnv,
	}); err != nil {
		t.Errorf("docker-compose.deploy.yml: %v", err)
	}
}

// runsArguments reports whether the scaffold has an entrypoint script that runs its arguments.
func runsArguments(t testing.TB, scaffold fs.FS) bool {
	found := false
	err := fs.WalkDir(scaffold, ".", func(name string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, err := fs.ReadFile(scaffold, name)
		found = found || strings.Contains(string(data), `exec "$@"`)
		return err
	})
	if err != nil {
		t.Errorf("read the scaffold: %v", err)
	}
	return found
}

// checkDockerignore scaffolds a project with env files and checks that docker build would
// not send them, which deploy refuses.
func checkDockerignore(t testing.TB, scaffold fs.FS) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, scaffold); err != nil {
		t.Fatalf("copy scaffold: %v", err)
	}
	for _, name := range []string{".env.deploy.production", ".env.deploy.staging", ".env", ".env.local"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("SECRET=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sent, err := docker.SentToBuild(dir, "Dockerfile", []string{".env.deploy.example", ".env.deploy.production", ".env.deploy.staging", ".env", ".env.local"})
	if err != nil {
		t.Errorf(".dockerignore: %v", err)
	} else if len(sent) > 0 {
		t.Errorf(".dockerignore must exclude env files; docker build would send %v", sent)
	}
}

// nonRootUser checks that the final stage's last USER instruction is a non-root numeric
// user matching the driver's container UID (and GID, if given), so host paths get the
// right owner.
func nonRootUser(dockerfile string, def driver.Defaults) error {
	var user string
	for line := range strings.Lines(dockerfile) {
		fields := strings.Fields(line)
		switch {
		case len(fields) >= 2 && strings.EqualFold(fields[0], "FROM"):
			user = "" // a new stage starts as root
		case len(fields) >= 2 && strings.EqualFold(fields[0], "USER"):
			user = fields[1]
		}
	}
	if user == "" {
		return fmt.Errorf("the final stage has no USER instruction, so the container runs as root")
	}
	uid, gid, hasGID := strings.Cut(user, ":")
	if uid != strconv.Itoa(def.ContainerUID) {
		return fmt.Errorf("USER %s does not match Defaults.ContainerUID %d (use a numeric UID)", user, def.ContainerUID)
	}
	if hasGID && gid != strconv.Itoa(def.ContainerGID) {
		return fmt.Errorf("USER %s does not match Defaults.ContainerGID %d", user, def.ContainerGID)
	}
	return nil
}
