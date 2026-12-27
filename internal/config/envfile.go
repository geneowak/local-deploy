package config

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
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

// ParseEnvBytes parses dotenv content without consulting the host process environment. Its
// errors name keys and lines, never values, which may be secret.
func ParseEnvBytes(data []byte) (map[string]string, error) {
	// The first pass finds the names that the file sets. With them, the second can mark
	// references to any other name. The library would replace those with nothing, which
	// silently cuts off a password such as pa$word.
	names, err := dotenv.ParseWithLookup(bytes.NewReader(data), func(string) (string, bool) { return "set", true })
	if err != nil {
		return nil, withoutValues(err)
	}
	const mark = "\x00"
	marked := false
	parsed, err := dotenv.ParseWithLookup(bytes.NewReader(data), func(name string) (string, bool) {
		if _, ok := names[name]; ok {
			return "", false
		}
		marked = true
		return mark, true
	})
	if err != nil {
		return nil, withoutValues(err)
	}
	for _, k := range slices.Sorted(maps.Keys(parsed)) {
		if k == "" || strings.ContainsFunc(k, unicode.IsSpace) {
			return nil, errors.New("a variable name is empty or contains a space")
		}
		if marked && strings.Contains(parsed[k], mark) {
			return nil, fmt.Errorf("the value of %s has a $ that refers to a variable the file does not set: put the value in single quotes to keep the $ as it is", k)
		}
	}

	// A variable that the file sets further down was still empty where it was used. Such a
	// value changes when every name has its final value from the start.
	final, err := dotenv.ParseWithLookup(bytes.NewReader(data), func(name string) (string, bool) {
		v, ok := parsed[name]
		return v, ok
	})
	if err != nil {
		return nil, withoutValues(err)
	}
	for _, k := range slices.Sorted(maps.Keys(parsed)) {
		if final[k] != parsed[k] {
			return nil, fmt.Errorf("the value of %s refers to a variable before the file sets it: set that variable once, above %s", k, k)
		}
	}
	return parsed, nil
}

var parseErrorStart = regexp.MustCompile(`^line \d+: [a-z ]+`)

// withoutValues drops what the parser quotes from the file: part of a value, when a quote is
// not closed or a value spans lines.
func withoutValues(err error) error {
	if start := strings.TrimSpace(parseErrorStart.FindString(err.Error())); start != "" {
		return fmt.Errorf("%s (not shown, as it may be secret)", start)
	}
	return errors.New("a value has a ${ that does not start a variable reference: put the value in single quotes to keep the $ as it is")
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
