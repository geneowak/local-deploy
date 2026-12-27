package config

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestParseEnvBytes_IsolationQuotesAndInterpolation(t *testing.T) {
	raw := []byte(`
# Deployment settings
DEPLOY_HOST=203.0.113.10
DEPLOY_DOMAIN=find-mass.com

# App variables
APP_NAME="Find Mass"
VITE_APP_TITLE="${APP_NAME} Portal"
BCRYPT_SECRET='$2y$10$usesomesillystringfore7hnbRJHxXVLeakoG8K30oukPsA.ztMG'
HASH_IN_QUOTES="p@ss#word!123" # trailing comment
MixedCase_Key=PreservedExactCase
`)

	parsed, err := ParseEnvBytes(raw)
	if err != nil {
		t.Fatalf("ParseEnvBytes unexpected error: %v", err)
	}

	if got := parsed["VITE_APP_TITLE"]; got != "Find Mass Portal" {
		t.Fatalf("in-file interpolation failed: got %q, want %q", got, "Find Mass Portal")
	}
	if want := "$2y$10$usesomesillystringfore7hnbRJHxXVLeakoG8K30oukPsA.ztMG"; parsed["BCRYPT_SECRET"] != want {
		t.Fatalf("single-quoted $ corrupted: got %q, want %q", parsed["BCRYPT_SECRET"], want)
	}
	if got := parsed["HASH_IN_QUOTES"]; got != "p@ss#word!123" {
		t.Fatalf("hash inside double quotes truncated: got %q", got)
	}
	if got := parsed["MixedCase_Key"]; got != "PreservedExactCase" {
		t.Fatalf("key case not preserved: got %q", got)
	}
}

// A $ that refers to nothing would silently cut the value short. The error must help to find
// it without printing the value, which may be a password.
func TestParseEnvBytes_ErrorsWithoutValues(t *testing.T) {
	t.Setenv("SHELL_hunter2", "the shell's variables must not count")
	for _, tc := range []struct{ raw, want string }{
		{"A=1\nDB_PASSWORD=pa$hunter2\n", "the value of DB_PASSWORD has a $"},
		{"DB_PASSWORD=\"pa${SHELL_hunter2}\"\n", "the value of DB_PASSWORD has a $"},
		{"APP_NAME=x\nDB_PASSWORD=\"${APP_NAME}$hunter2\"\n", "the value of DB_PASSWORD has a $"},
		{"VITE_KEY=${KEY}\nKEY=hunter2\n", "the value of VITE_KEY refers to a variable before the file sets it"},
		{"VITE_KEY=${KEY:-default}\nKEY=hunter2\n", "the value of VITE_KEY refers to a variable before the file sets it"},
		{"KEY=hunter2:${KEY}\n", "the value of KEY refers to a variable before the file sets it"},
		{"A=${B}\nB=${C}\nC=hunter2\n", "refers to a variable before the file sets it"},
		{"DB_PASSWORD=hunter2${\n", "a value has a ${"},
		{"DB_PASSWORD=\"hunter2\nB=2\n", "unterminated quoted value"},
		{"KEY=-----BEGIN\nhunter2/+\n", "line 2: unexpected character"},
		{"KEY=-----BEGIN\nhunter2 KEY-----\n", "line 2: key cannot contain a space"},
	} {
		_, err := ParseEnvBytes([]byte(tc.raw))
		if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("ParseEnvBytes(%q) = %v, want %q and no value", tc.raw, err, tc.want)
		}
	}
	env, err := ParseEnvBytes([]byte("A=pa$$word\nB='pa$word'\nC=\"pa\\$word\"\nD=5$\nE=\"${A}!\"\nF=${G:-default}\nG=\n"))
	want := map[string]string{"A": "pa$word", "B": "pa$word", "C": "pa$word", "D": "5$", "E": "pa$word!", "F": "default", "G": ""}
	if err != nil || !maps.Equal(env, want) {
		t.Errorf("literal $: %q, %v, want %q", env, err, want)
	}
}

func TestSplitDeployAndAppEnv(t *testing.T) {
	input := map[string]string{
		"DEPLOY_HOST":   "192.0.2.5",
		"DEPLOY_DOMAIN": "example.com",
		"APP_KEY":       "base64:abc=",
		"DB_PASSWORD":   "secret",
	}
	deployEnv, appEnv := SplitDeployAndAppEnv(input)

	if len(deployEnv) != 2 || deployEnv["DEPLOY_HOST"] != "192.0.2.5" {
		t.Fatalf("unexpected deployEnv: %#v", deployEnv)
	}
	if len(appEnv) != 2 || appEnv["APP_KEY"] != "base64:abc=" {
		t.Fatalf("unexpected appEnv: %#v", appEnv)
	}
	if _, leaked := appEnv["DEPLOY_HOST"]; leaked {
		t.Fatal("DEPLOY_HOST leaked into appEnv")
	}
}

func TestMergeServerEnv_NeverDeletesAndAppliesHook(t *testing.T) {
	existing := map[string]string{
		"APP_KEY":              "base64:oldkey=",
		"SERVER_ONLY_API_KEY":  "keep-me",
		"UNCHANGED_VAR":        "same",
		"DEPLOY_SHOULD_STRIP1": "bad",
	}
	incoming := map[string]string{
		"APP_KEY":              "base64:newkey=",
		"NEW_FEATURE_FLAG":     "true",
		"UNCHANGED_VAR":        "same",
		"DEPLOY_SHOULD_STRIP2": "bad",
	}

	hook := func(previous, merged map[string]string) []string {
		if previous["APP_KEY"] != "" && merged["APP_KEY"] != previous["APP_KEY"] {
			merged["APP_PREVIOUS_KEYS"] = previous["APP_KEY"]
		}
		merged["DEPLOY_FROM_HOOK"] = "must be dropped"
		previous["SERVER_ONLY_API_KEY"] = "hooks get a copy of the server env"
		return []string{"Rotated previous APP_KEY into APP_PREVIOUS_KEYS"}
	}

	res := MergeServerEnv(existing, incoming, hook, nil)

	if _, ok := res.Merged["DEPLOY_SHOULD_STRIP1"]; ok {
		t.Fatal("DEPLOY_SHOULD_STRIP1 was not stripped")
	}
	if _, ok := res.Merged["DEPLOY_SHOULD_STRIP2"]; ok {
		t.Fatal("DEPLOY_SHOULD_STRIP2 was not stripped")
	}
	if _, ok := res.Merged["DEPLOY_FROM_HOOK"]; ok {
		t.Fatal("DEPLOY_* key added by the hook was not stripped")
	}
	if len(res.Notes) != 1 {
		t.Fatalf("Notes = %v", res.Notes)
	}
	if res.Merged["SERVER_ONLY_API_KEY"] != "keep-me" {
		t.Fatal("server-only key was deleted during merge")
	}
	if res.Merged["APP_KEY"] != "base64:newkey=" {
		t.Fatalf("APP_KEY not updated: %q", res.Merged["APP_KEY"])
	}
	if res.Merged["APP_PREVIOUS_KEYS"] != "base64:oldkey=" {
		t.Fatalf("APP_PREVIOUS_KEYS not populated by hook: %q", res.Merged["APP_PREVIOUS_KEYS"])
	}

	wantAdded := []string{"APP_PREVIOUS_KEYS", "NEW_FEATURE_FLAG"}
	if !slices.Equal(res.Added, wantAdded) {
		t.Fatalf("Added = %v, want %v", res.Added, wantAdded)
	}
	if !slices.Equal(res.Updated, []string{"APP_KEY"}) {
		t.Fatalf("Updated = %v, want [APP_KEY]", res.Updated)
	}
	if !slices.Equal(res.Retained, []string{"SERVER_ONLY_API_KEY"}) {
		t.Fatalf("Retained = %v, want [SERVER_ONLY_API_KEY]", res.Retained)
	}
	if !slices.Equal(res.Unchanged, []string{"UNCHANGED_VAR"}) {
		t.Fatalf("Unchanged = %v, want [UNCHANGED_VAR]", res.Unchanged)
	}
}

// DEPLOY_ENV_UNSET deletes server keys, even ones a hook would add back.
func TestMergeServerEnv_Unset(t *testing.T) {
	existing := map[string]string{"OLD_SECRET": "leaked", "APP_PREVIOUS_KEYS": "base64:compromised=", "KEEP": "1", "APP_KEY": "base64:a="}
	incoming := map[string]string{"APP_KEY": "base64:b="}
	hook := func(previous, merged map[string]string) []string {
		merged["APP_PREVIOUS_KEYS"] = previous["APP_KEY"]
		return nil
	}
	res := MergeServerEnv(existing, incoming, hook, []string{"OLD_SECRET", "APP_PREVIOUS_KEYS", "NEVER_SET"})
	if _, ok := res.Merged["OLD_SECRET"]; ok {
		t.Fatal("OLD_SECRET was kept")
	}
	if _, ok := res.Merged["APP_PREVIOUS_KEYS"]; ok {
		t.Fatal("the hook brought back an unset key")
	}
	if !slices.Equal(res.Removed, []string{"OLD_SECRET", "APP_PREVIOUS_KEYS"}) || !slices.Equal(res.Retained, []string{"KEEP"}) {
		t.Fatalf("Removed = %v, Retained = %v", res.Removed, res.Retained)
	}
}

func TestFormatEnvFile_LosslessRoundTrip(t *testing.T) {
	original := map[string]string{
		"APP_KEY":         "base64:7x+9/abc123=",
		"APP_NAME":        "My Awesome App",
		"BCRYPT":          "$2y$10$abcdefghijklmnopqrstuv",
		"COMPLEX_MIX":     `it's "quoted" with $DOLLAR and ${BRACES} and \backslash`,
		"EMPTY_VAL":       "",
		"HASH_VAL":        "value # not a comment",
		"MULTILINE_CERT":  "-----BEGIN KEY-----\nline1\nline2\n-----END KEY-----",
		"SIMPLE_URL":      "https://find-mass.com:8443/up",
		"DEPLOY_STRIP_ME": "never-written",
	}

	formatted := FormatEnvFile(original)
	reparsed, err := ParseEnvBytes([]byte(formatted))
	if err != nil {
		t.Fatalf("reparsing formatted env failed: %v\nformatted:\n%s", err, formatted)
	}

	delete(original, "DEPLOY_STRIP_ME")
	if !maps.Equal(reparsed, original) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v\nformatted:\n%s", reparsed, original, formatted)
	}
}
