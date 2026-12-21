package config

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

const DeployEnvPrefix = "DEPLOY_"

// MergeHook adjusts a merged server env in place and returns notes for the user. previous is
// the server's env before the merge. A hook must not delete keys. See driver.Hooks.MergeEnv.
type MergeHook func(previous, merged map[string]string) (notes []string)

// MergeResult captures the outcome of merging local application env vars into a
// remote server's shared/.env without ever recording secret values in log summaries.
type MergeResult struct {
	Merged    map[string]string
	Added     []string
	Updated   []string
	Retained  []string
	Unchanged []string
	Removed   []string // keys deleted because the deploy asked to unset them
	Notes     []string
}

// ParseEnvFile reads and parses a dotenv file in strict isolation from os.Getenv().
// Variable interpolation (${VAR}) resolves only against variables defined earlier in the same file.
func ParseEnvFile(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read env file %q: %w", path, err)
	}
	parsed, err := ParseEnvBytes(data)
	if err != nil {
		return nil, fmt.Errorf("parse env file %q: %w", path, err)
	}
	return parsed, nil
}

// ParseEnvBytes parses dotenv content without consulting the host process environment.
func ParseEnvBytes(data []byte) (map[string]string, error) {
	isolatedLookup := func(string) (string, bool) {
		return "", false
	}
	parsed, err := dotenv.ParseWithLookup(bytes.NewReader(data), isolatedLookup)
	if err != nil {
		return nil, err
	}
	for k := range parsed {
		if k == "" || strings.ContainsFunc(k, unicode.IsSpace) {
			return nil, fmt.Errorf("invalid variable name %q", k)
		}
	}
	return parsed, nil
}

// SplitDeployAndAppEnv separates DEPLOY_* tool configuration from runtime application variables.
func SplitDeployAndAppEnv(all map[string]string) (deployEnv, appEnv map[string]string) {
	deployEnv = make(map[string]string)
	appEnv = make(map[string]string)
	for k, v := range all {
		if strings.HasPrefix(k, DeployEnvPrefix) {
			deployEnv[k] = v
		} else {
			appEnv[k] = v
		}
	}
	return deployEnv, appEnv
}

// MergeServerEnv merges the local application env into the server's shared/.env:
//   - new keys are added and changed keys are updated;
//   - keys that only the server has are kept, unless listed in unset (DEPLOY_ENV_UNSET);
//   - DEPLOY_* keys are dropped, so tool settings never reach the app;
//   - hook, if non-nil, then adjusts the result (e.g. Laravel's APP_PREVIOUS_KEYS);
//   - keys in unset are deleted last, so the hook cannot bring them back.
//
// The result lists key names only, so it is safe to print.
func MergeServerEnv(existing, incoming map[string]string, hook MergeHook, unset []string) MergeResult {
	existing, incoming = stripDeployKeys(existing), stripDeployKeys(incoming)
	merged := maps.Clone(existing)
	maps.Copy(merged, incoming)

	var notes []string
	if hook != nil {
		notes = hook(maps.Clone(existing), merged)
		merged = stripDeployKeys(merged)
	}

	res := MergeResult{Merged: merged, Notes: notes}
	for _, k := range unset {
		if _, ok := merged[k]; ok {
			delete(merged, k)
			res.Removed = append(res.Removed, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(merged)) {
		old, existed := existing[k]
		_, local := incoming[k]
		switch {
		case !existed:
			res.Added = append(res.Added, k)
		case old != merged[k]:
			res.Updated = append(res.Updated, k)
		case local:
			res.Unchanged = append(res.Unchanged, k)
		default:
			res.Retained = append(res.Retained, k)
		}
	}
	return res
}

// FormatEnvFile renders the app env without DEPLOY_* keys, for the server's shared/.env:
// a deterministic, sorted file that round-trips losslessly through ParseEnvBytes without
// unexpected variable expansion or comment truncation.
func FormatEnvFile(env map[string]string) string { return FormatEnv(stripDeployKeys(env)) }

// FormatEnv renders every key of env like FormatEnvFile, DEPLOY_* keys included.
func FormatEnv(env map[string]string) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(env)) {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(formatEnvValue(env[k]))
		b.WriteByte('\n')
	}
	return b.String()
}

func formatEnvValue(val string) string {
	if val == "" {
		return ""
	}
	if isSafeUnquoted(val) {
		return val
	}
	// Single quotes keep everything literal (e.g. bcrypt '$2y$10$...'), except that the
	// parser still treats a backslash as an escape there, so values with one need double quotes.
	if !strings.ContainsAny(val, "'\\\n\r\t") {
		return "'" + val + "'"
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(val); i++ {
		switch val[i] {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '$':
			b.WriteString(`\$`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteByte(val[i])
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isSafeUnquoted(val string) bool {
	for i := 0; i < len(val); i++ {
		c := val[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		isSafePunct := c == '_' || c == '-' || c == '.' || c == '/' || c == ':' || c == '@' || c == '+' || c == ',' || c == '='
		if !isAlphaNum && !isSafePunct {
			return false
		}
	}
	return true
}

func stripDeployKeys(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		if !strings.HasPrefix(k, DeployEnvPrefix) {
			out[k] = v
		}
	}
	return out
}
