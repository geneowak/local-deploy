package laravel_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/driver/drivertest"
	"github.com/geneowak/local-deploy/internal/drivers/laravel"
)

func TestDriver(t *testing.T) { drivertest.Run(t, &laravel.Driver) }

func TestValidate(t *testing.T) {
	d := &laravel.Driver
	if _, err := d.Validate(map[string]string{"APP_URL": "https://example.com"}); err == nil || !strings.Contains(err.Error(), "APP_KEY") {
		t.Fatalf("missing APP_KEY: %v", err)
	}
	warnings, err := d.Validate(map[string]string{"APP_KEY": "k", "APP_URL": "u", "APP_ENV": "production", "APP_DEBUG": "TRUE", "DB_CONNECTION": "pgsql"})
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "APP_DEBUG") {
		t.Fatalf("debug warning = %q, %v", warnings, err)
	}
	if warnings, _ := d.Validate(map[string]string{"APP_KEY": "k", "APP_URL": "u", "APP_ENV": "local", "APP_DEBUG": "true", "DB_CONNECTION": "pgsql"}); warnings != nil {
		t.Fatalf("unexpected warnings outside production: %q", warnings)
	}
	// An SQLite file inside the image is lost with every deploy.
	for _, tc := range []struct {
		connection, database, url string
		warn                      bool
	}{
		{"", "", "", true}, // Laravel's default is database/database.sqlite
		{"sqlite", "", "", true},
		{"sqlite", "/var/www/html/database/app.sqlite", "", true},
		{"sqlite", "/var/www/html/storage/database/app.sqlite", "", false},
		{"pgsql", "app", "", false},
		{"", "", "pgsql://db/app", false},
	} {
		env := map[string]string{"APP_KEY": "k", "APP_URL": "u", "DB_CONNECTION": tc.connection, "DB_DATABASE": tc.database, "DB_URL": tc.url}
		if warnings, err := d.Validate(env); err != nil || (len(warnings) == 1) != tc.warn {
			t.Errorf("%+v: warnings %q, %v", tc, warnings, err)
		}
	}
}

// merge mimics config.MergeServerEnv: the server env overlaid with the local env, then the hook.
func merge(server, local map[string]string) (map[string]string, []string) {
	merged := maps.Clone(server)
	maps.Copy(merged, local)
	return merged, laravel.Driver.Hooks.MergeEnv(server, merged)
}

func TestMergeEnv_KeepsPreviousAppKeys(t *testing.T) {
	server := map[string]string{"APP_KEY": "key1"}

	m, notes := merge(server, map[string]string{"APP_KEY": "key2"})
	if m["APP_PREVIOUS_KEYS"] != "key1" || len(notes) != 1 {
		t.Fatalf("first rotation: %v %v", m, notes)
	}
	if again, notes := merge(m, map[string]string{"APP_KEY": "key2"}); again["APP_PREVIOUS_KEYS"] != "key1" || notes != nil {
		t.Fatalf("redeploying the same key changed APP_PREVIOUS_KEYS: %v %v", again, notes)
	}
	m, _ = merge(m, map[string]string{"APP_KEY": "key3"})
	if m["APP_PREVIOUS_KEYS"] != "key2,key1" {
		t.Fatalf("second rotation: %q", m["APP_PREVIOUS_KEYS"])
	}
	// Rotating back to key1 drops it from the previous keys.
	m, _ = merge(m, map[string]string{"APP_KEY": "key1"})
	if m["APP_PREVIOUS_KEYS"] != "key3,key2" {
		t.Fatalf("rotate back: %q", m["APP_PREVIOUS_KEYS"])
	}
	// A first deploy (no server key) adds nothing.
	if m, notes := merge(map[string]string{}, map[string]string{"APP_KEY": "key1"}); m["APP_PREVIOUS_KEYS"] != "" || notes != nil {
		t.Fatalf("first deploy: %v %v", m, notes)
	}
}
