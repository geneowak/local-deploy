package config

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestResolveEnvFilePath(t *testing.T) {
	dir := "/workspace/my-app"

	if got := ResolveEnvFilePath(dir, "", ""); got != filepath.Join(dir, ".env.deploy") {
		t.Fatalf("default path = %q, want .env.deploy", got)
	}
	if got := ResolveEnvFilePath(dir, "production", ""); got != filepath.Join(dir, ".env.deploy.production") {
		t.Fatalf("env path = %q, want .env.deploy.production", got)
	}
	if got := ResolveEnvFilePath(dir, "production", "configs/custom.env"); got != filepath.Join(dir, "configs/custom.env") {
		t.Fatalf("relative explicit config = %q", got)
	}
	if got := ResolveEnvFilePath(dir, "production", "/etc/secrets/prod.env"); got != "/etc/secrets/prod.env" {
		t.Fatalf("absolute explicit config = %q", got)
	}
}

func TestParseEnvBytes_IsolationQuotesAndInterpolation(t *testing.T) {
	t.Setenv("LOCAL_SHELL_SECRET", "MUST_NEVER_LEAK")

	raw := []byte(`
# Deployment settings
DEPLOY_HOST=203.0.113.10
DEPLOY_DOMAIN=find-mass.com

# App variables
APP_NAME="Find Mass"
VITE_APP_TITLE="${APP_NAME} Portal"
LEAK_CHECK="${LOCAL_SHELL_SECRET}"
BCRYPT_SECRET='$2y$10$usesomesillystringfore7hnbRJHxXVLeakoG8K30oukPsA.ztMG'
HASH_IN_QUOTES="p@ss#word!123" # trailing comment
MixedCase_Key=PreservedExactCase
`)

	parsed, err := ParseEnvBytes(raw)
	if err != nil {
		t.Fatalf("ParseEnvBytes unexpected error: %v", err)
	}

	if got := parsed["LEAK_CHECK"]; got != "" {
		t.Fatalf("host env leaked into .env parse: got %q, want empty string", got)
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

	hook := func(ex, inc map[string]string) (map[string]string, []string) {
		out := make(map[string]string, len(ex)+len(inc)+1)
		for k, v := range ex {
			out[k] = v
		}
		for k, v := range inc {
			out[k] = v
		}
		if ex["APP_KEY"] != "" && inc["APP_KEY"] != ex["APP_KEY"] {
			out["APP_PREVIOUS_KEYS"] = ex["APP_KEY"]
		}
		return out, []string{"Rotated previous APP_KEY into APP_PREVIOUS_KEYS"}
	}

	res := MergeServerEnv(existing, incoming, hook)

	if _, ok := res.Merged["DEPLOY_SHOULD_STRIP1"]; ok {
		t.Fatal("DEPLOY_SHOULD_STRIP1 was not stripped")
	}
	if _, ok := res.Merged["DEPLOY_SHOULD_STRIP2"]; ok {
		t.Fatal("DEPLOY_SHOULD_STRIP2 was not stripped")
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
	if !reflect.DeepEqual(res.Added, wantAdded) {
		t.Fatalf("Added = %v, want %v", res.Added, wantAdded)
	}
	if !reflect.DeepEqual(res.Updated, []string{"APP_KEY"}) {
		t.Fatalf("Updated = %v, want [APP_KEY]", res.Updated)
	}
	if !reflect.DeepEqual(res.Retained, []string{"SERVER_ONLY_API_KEY"}) {
		t.Fatalf("Retained = %v, want [SERVER_ONLY_API_KEY]", res.Retained)
	}
	if !reflect.DeepEqual(res.Unchanged, []string{"UNCHANGED_VAR"}) {
		t.Fatalf("Unchanged = %v, want [UNCHANGED_VAR]", res.Unchanged)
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
	if !reflect.DeepEqual(reparsed, original) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v\nformatted:\n%s", reparsed, original, formatted)
	}
}
