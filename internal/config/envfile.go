package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
)

const DeployEnvPrefix = "DEPLOY_"

// EnvMergeHook allows an AppDriver to inspect and transform merged server env vars
// (for example, rotating a changed Laravel APP_KEY into APP_PREVIOUS_KEYS).
type EnvMergeHook func(existing, incoming map[string]string) (merged map[string]string, notes []string)

// MergeResult captures the outcome of merging local application env vars into a
// remote server's shared/.env without ever recording secret values in log summaries.
type MergeResult struct {
	Merged    map[string]string
	Added     []string
	Updated   []string
	Retained  []string
	Unchanged []string
	Notes     []string
}

// ResolveEnvFilePath determines which .env.deploy file to load.
// Explicit --config takes precedence over --env, which defaults to ".env.deploy".
func ResolveEnvFilePath(projectDir, envName, explicitConfig string) string {
	if strings.TrimSpace(explicitConfig) != "" {
		if filepath.IsAbs(explicitConfig) {
			return explicitConfig
		}
		return filepath.Join(projectDir, explicitConfig)
	}
	envName = strings.TrimSpace(envName)
	if envName != "" {
		return filepath.Join(projectDir, ".env.deploy."+envName)
	}
	return filepath.Join(projectDir, ".env.deploy")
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

// MergeServerEnv safely merges incoming application variables into an existing server .env map:
//   - New keys are added.
//   - Changed keys are updated.
//   - Keys present only on the server are retained (never deleted).
//   - DEPLOY_* keys are stripped defensively so tool config never leaks into shared/.env.
//   - Optional driver hook runs after base merge (e.g. APP_KEY rotation).
func MergeServerEnv(existing, incoming map[string]string, hook EnvMergeHook) MergeResult {
	cleanExisting := stripDeployKeys(existing)
	cleanIncoming := stripDeployKeys(incoming)

	merged := make(map[string]string, len(cleanExisting)+len(cleanIncoming))
	var added, updated, retained, unchanged []string

	for k, v := range cleanExisting {
		merged[k] = v
		if _, ok := cleanIncoming[k]; !ok {
			retained = append(retained, k)
		}
	}

	for k, incVal := range cleanIncoming {
		if oldVal, exists := cleanExisting[k]; !exists {
			merged[k] = incVal
			added = append(added, k)
		} else if oldVal != incVal {
			merged[k] = incVal
			updated = append(updated, k)
		} else {
			unchanged = append(unchanged, k)
		}
	}

	var notes []string
	if hook != nil {
		hookMerged, hookNotes := hook(cleanExisting, cleanIncoming)
		if hookMerged != nil {
			hookClean := stripDeployKeys(hookMerged)
			// Reconcile added/updated tracking if the hook injected or adjusted keys (e.g. APP_PREVIOUS_KEYS).
			for k, v := range hookClean {
				oldVal, existed := cleanExisting[k]
				prevMergedVal, wasInMerged := merged[k]
				merged[k] = v
				if !existed && !wasInMerged {
					added = appendUnique(added, k)
				} else if existed && oldVal != v && prevMergedVal != v {
					updated = appendUnique(updated, k)
					retained = removeKey(retained, k)
					unchanged = removeKey(unchanged, k)
				}
			}
		}
		notes = hookNotes
	}

	sort.Strings(added)
	sort.Strings(updated)
	sort.Strings(retained)
	sort.Strings(unchanged)

	return MergeResult{
		Merged:    merged,
		Added:     added,
		Updated:   updated,
		Retained:  retained,
		Unchanged: unchanged,
		Notes:     notes,
	}
}

// FormatEnvFile renders a deterministic, sorted .env file that round-trips losslessly
// through ParseEnvBytes without unexpected variable expansion or comment truncation.
func FormatEnvFile(env map[string]string) string {
	clean := stripDeployKeys(env)
	keys := make([]string, 0, len(clean))
	for k := range clean {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(formatEnvValue(clean[k]))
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
	// If value contains '$' or '"' or '\' without single quotes or control chars,
	// single quotes preserve literal characters cleanly (e.g. bcrypt '$2y$10$...').
	if !strings.ContainsAny(val, "'\n\r\t") {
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

func appendUnique(slice []string, item string) []string {
	for _, s := range slice {
		if s == item {
			return slice
		}
	}
	return append(slice, item)
}

func removeKey(slice []string, target string) []string {
	out := slice[:0]
	for _, s := range slice {
		if s != target {
			out = append(out, s)
		}
	}
	return out
}
