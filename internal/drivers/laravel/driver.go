// Package laravel is the driver for Laravel applications (PHP-FPM and nginx in one image,
// with optional queue and scheduler sidecars).
package laravel

import (
	"embed"
	"slices"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

//go:embed nginx/*.tmpl
var templates embed.FS

//go:embed all:scaffold
var scaffold embed.FS

// Driver deploys Laravel applications.
var Driver = driver.Driver{
	Name:        "laravel",
	Description: "Laravel application (PHP-FPM + nginx, optional queue and scheduler sidecars)",
	Defaults: driver.Defaults{
		ContainerPort:     8080,
		ContainerUID:      1337,
		ContainerGID:      1000,
		HealthPath:        "/up",
		ClientMaxBodySize: "50m",
		StopGracePeriod:   65 * time.Second,
		ReleaseCommand:    "php artisan migrate --force",
	},
	Rollback: driver.RollbackPolicy{
		Mode:   driver.RollbackForbidden,
		Reason: "each release runs database migrations, so an older release may not match the schema; fix forward with a new deploy",
	},
	BuildArgPrefixes: []string{"VITE_"},
	RequiredEnv:      []string{"APP_KEY", "APP_URL"},
	// storage/ is bind-mounted from data/storage. Each directory the app writes into is
	// listed, because ownership is never applied recursively.
	Paths: []driver.Path{
		{Rel: "data/storage", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/app", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/app/public", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/database", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/framework", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/framework/cache", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/framework/sessions", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/framework/views", Kind: driver.Dir, Mode: 0o775},
		{Rel: "data/storage/logs", Kind: driver.Dir, Mode: 0o775},
	},
	Templates: driver.MustSub(templates, "nginx"),
	Scaffold:  driver.MustSub(scaffold, "scaffold"),
	Hooks: driver.Hooks{
		Validate: validate,
		MergeEnv: keepPreviousAppKey,
	},
}

func validate(env map[string]string) (warnings []string, err error) {
	if strings.EqualFold(strings.TrimSpace(env["APP_ENV"]), "production") && strings.EqualFold(strings.TrimSpace(env["APP_DEBUG"]), "true") {
		warnings = append(warnings, "APP_DEBUG=true with APP_ENV=production shows stack traces, and possibly secrets, to visitors")
	}
	if c := env["DB_CONNECTION"]; (c == "" || c == "sqlite") && env["DB_URL"] == "" && !strings.Contains(env["DB_DATABASE"], "/storage/") {
		warnings = append(warnings, "every deploy replaces an SQLite database outside storage/: set DB_CONNECTION, and for SQLite also "+
			"DB_DATABASE=/var/www/html/storage/database/database.sqlite")
	}
	return warnings, nil
}

// keepPreviousAppKey adds a replaced APP_KEY to APP_PREVIOUS_KEYS, so Laravel can still
// decrypt cookies and payloads encrypted with the old key.
func keepPreviousAppKey(previous, merged map[string]string) []string {
	oldKey, newKey := strings.TrimSpace(previous["APP_KEY"]), strings.TrimSpace(merged["APP_KEY"])
	if oldKey == "" || newKey == "" || oldKey == newKey {
		return nil
	}
	keys := []string{oldKey}
	for k := range strings.SplitSeq(merged["APP_PREVIOUS_KEYS"], ",") {
		if k = strings.TrimSpace(k); k != "" && k != newKey && k != oldKey && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	merged["APP_PREVIOUS_KEYS"] = strings.Join(keys, ",")
	return []string{"APP_KEY changed: the previous key was added to APP_PREVIOUS_KEYS"}
}
