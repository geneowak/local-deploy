package laravel

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/examples"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
)

//go:embed nginx/*.tmpl
var nginxTemplatesFS embed.FS

func init() {
	drivers.Register(New())
}

// Driver implements drivers.AppDriver for Laravel applications.
type Driver struct{}

func New() *Driver {
	return &Driver{}
}

func (d *Driver) Name() string {
	return "laravel"
}

func (d *Driver) Description() string {
	return "Deploy a Laravel application (PHP-FPM + Nginx + Queue/Cron support)"
}

func (d *Driver) Defaults() config.DriverDefaults {
	return config.DriverDefaults{
		ContainerPort:     8080,
		ContainerUID:      1337,
		ContainerGID:      1000,
		HealthPath:        "/up",
		ClientMaxBodySize: "50m",
		StopGracePeriod:   65 * time.Second,
		DisableRollback:   true,
	}
}

func (d *Driver) RollbackPolicy() (drivers.RollbackMode, string) {
	return drivers.RollbackForbidden,
		"Laravel runs database migrations on container entry (php artisan migrate --force), so rolling back can break database schema compatibility; fix forward by running `local-deploy laravel deploy`"
}

func (d *Driver) ProxyTemplates(webserver string) (fs.FS, error) {
	if webserver != "nginx" {
		return nil, fmt.Errorf("laravel driver does not bundle templates for webserver %q", webserver)
	}
	return fs.Sub(nginxTemplatesFS, "nginx")
}

func (d *Driver) ExtractBuildArgs(
	appEnv map[string]string,
	extraBuildArgs []string,
	dockerfileContent string,
) (map[string]string, []string, error) {
	args, err := drivers.CollectPrefixedBuildArgs(appEnv, []string{"VITE_"}, extraBuildArgs, dockerfileContent)
	if err != nil {
		return nil, nil, err
	}
	var warnings []string
	for k := range args {
		upper := strings.ToUpper(k)
		if strings.HasPrefix(upper, "VITE_") && (strings.Contains(upper, "SECRET") || strings.Contains(upper, "PRIVATE")) {
			warnings = append(warnings, fmt.Sprintf("%s is compiled into public client-side JavaScript bundles; verify it does not contain a server secret", k))
		}
	}
	sort.Strings(warnings)
	return args, warnings, nil
}

func (d *Driver) ValidateConfig(_ *config.Config, appEnv map[string]string, _ string) ([]string, error) {
	var missing []string
	if strings.TrimSpace(appEnv["APP_KEY"]) == "" {
		missing = append(missing, "APP_KEY")
	}
	if strings.TrimSpace(appEnv["APP_URL"]) == "" {
		missing = append(missing, "APP_URL")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("laravel configuration missing required variable(s): %s", strings.Join(missing, ", "))
	}

	var warnings []string
	if strings.EqualFold(strings.TrimSpace(appEnv["APP_ENV"]), "production") &&
		strings.EqualFold(strings.TrimSpace(appEnv["APP_DEBUG"]), "true") {
		warnings = append(warnings, "APP_ENV=production has APP_DEBUG=true enabled; stack traces and secrets may be exposed publicly")
	}
	return warnings, nil
}

// OnEnvMerge rotates a changed APP_KEY into comma-separated APP_PREVIOUS_KEYS without duplicates
// so Laravel can continue decrypting existing cookies/payloads seamlessly across key rotations.
func (d *Driver) OnEnvMerge(existing, incoming map[string]string) (map[string]string, []string) {
	merged := make(map[string]string, len(existing)+len(incoming)+1)
	for k, v := range existing {
		merged[k] = v
	}
	for k, v := range incoming {
		merged[k] = v
	}

	oldKey := strings.TrimSpace(existing["APP_KEY"])
	newKey := strings.TrimSpace(incoming["APP_KEY"])
	if oldKey == "" || newKey == "" || oldKey == newKey {
		return merged, nil
	}

	basePrev := existing["APP_PREVIOUS_KEYS"]
	if incPrev, ok := incoming["APP_PREVIOUS_KEYS"]; ok && strings.TrimSpace(incPrev) != "" {
		basePrev = incPrev
	}

	seen := map[string]bool{newKey: true}
	rotated := []string{oldKey}
	seen[oldKey] = true

	for _, part := range strings.Split(basePrev, ",") {
		k := strings.TrimSpace(part)
		if k != "" && !seen[k] {
			seen[k] = true
			rotated = append(rotated, k)
		}
	}

	merged["APP_PREVIOUS_KEYS"] = strings.Join(rotated, ",")
	return merged, []string{"Rotated previous APP_KEY into APP_PREVIOUS_KEYS"}
}

// PrepareServer pre-creates persistent Laravel storage directories and pre-touches any bind-mounted
// SQLite database file with non-root container ownership before `docker compose up` runs.
func (d *Driver) PrepareServer(
	ctx context.Context,
	runner drivers.RemoteRunner,
	cfg *config.Config,
	_ map[string]string,
	composePaths []string,
) error {
	appDir := cfg.AppDeployDir()
	storageDirs := []string{
		path.Join(appDir, "data/storage/app/public"),
		path.Join(appDir, "data/storage/framework/sessions"),
		path.Join(appDir, "data/storage/framework/views"),
		path.Join(appDir, "data/storage/framework/cache"),
		path.Join(appDir, "data/storage/logs"),
	}

	var quotedDirs []string
	for _, dir := range storageDirs {
		quotedDirs = append(quotedDirs, shellSingleQuote(dir))
	}
	mkdirCmd := fmt.Sprintf(
		"mkdir -p %s && chown -R %d:%d %s",
		strings.Join(quotedDirs, " "),
		cfg.ContainerUID,
		cfg.ContainerGID,
		shellSingleQuote(path.Join(appDir, "data")),
	)
	if _, err := runner.RunSudo(ctx, mkdirCmd); err != nil {
		return fmt.Errorf("prepare laravel storage directories: %w", err)
	}

	for _, hostPath := range composePaths {
		cleanPath := strings.TrimSpace(hostPath)
		if !strings.HasSuffix(strings.ToLower(cleanPath), ".sqlite") {
			continue
		}
		if !strings.HasPrefix(cleanPath, "/") {
			cleanPath = path.Join(appDir, cleanPath)
		}
		parentDir := path.Dir(cleanPath)
		sqliteCmd := fmt.Sprintf(
			"mkdir -p %s && touch %s && chmod 0664 %s && chown %d:%d %s %s",
			shellSingleQuote(parentDir),
			shellSingleQuote(cleanPath),
			shellSingleQuote(cleanPath),
			cfg.ContainerUID,
			cfg.ContainerGID,
			shellSingleQuote(parentDir),
			shellSingleQuote(cleanPath),
		)
		if _, err := runner.RunSudo(ctx, sqliteCmd); err != nil {
			return fmt.Errorf("prepare sqlite file %q: %w", cleanPath, err)
		}
	}

	return nil
}

func (d *Driver) ExampleFS() fs.FS {
	return examples.SubFS("laravel")
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
