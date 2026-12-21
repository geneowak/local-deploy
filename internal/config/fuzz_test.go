package config

import (
	"regexp"
	"strings"
	"testing"
)

// FuzzEnvRoundTrip checks that any value written by FormatEnvFile reads back unchanged,
// so syncing shared/.env never corrupts a secret.
func FuzzEnvRoundTrip(f *testing.F) {
	for _, seed := range []string{"", "plain", "with space", `quote"s`, "it's", "line\nbreak", `back\slash`, "$HOME", "#hash", " padded ", "tab\tvalue", "=equals="} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, value string) {
		in := map[string]string{"APP_VALUE": value, "OTHER": "x"}
		out, err := ParseEnvBytes([]byte(FormatEnvFile(in)))
		if err != nil {
			t.Fatalf("formatted file does not parse: %v\n%s", err, FormatEnvFile(in))
		}
		if out["APP_VALUE"] != value || out["OTHER"] != "x" || len(out) != 2 {
			t.Fatalf("round trip of %q = %q (all: %q)\n%s", value, out["APP_VALUE"], out, FormatEnvFile(in))
		}
	})
}

// FuzzParseEnvBytes checks that the parser never panics and returns no empty or blank keys.
func FuzzParseEnvBytes(f *testing.F) {
	for _, seed := range []string{"A=1\n", "export A=1", "A='x\ny'", `A="${B}"`, "# c\n\nA = 1 # c", "=x", "A"} {
		f.Add([]byte(seed))
	}
	key := regexp.MustCompile(`^[^\s=]+$`)
	f.Fuzz(func(t *testing.T, data []byte) {
		values, err := ParseEnvBytes(data)
		if err != nil {
			return
		}
		for k := range values {
			if !key.MatchString(k) {
				t.Fatalf("parsed invalid key %q from %q", k, data)
			}
		}
	})
}

// FuzzSanitizeDomain checks that every valid domain becomes a safe single path segment and
// compose project name. (Injectivity, so two domains never share a directory, is Phase 8.)
func FuzzSanitizeDomain(f *testing.F) {
	for _, seed := range []string{"example.com", "a-b.example.com", "EXAMPLE.com", "xn--bcher-kva.example"} {
		f.Add(seed)
	}
	safe := regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	f.Fuzz(func(t *testing.T, domain string) {
		if !domainRegex.MatchString(strings.ToLower(domain)) {
			return
		}
		got := SanitizeDomain(domain)
		if !safe.MatchString(got) || len(got) > 253 {
			t.Fatalf("SanitizeDomain(%q) = %q, not a safe path segment", domain, got)
		}
	})
}
