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
// compose project name, and that two different domains never get the same name (C-03).
func FuzzSanitizeDomain(f *testing.F) {
	f.Add("foo-bar.example.com", "foo.bar-example.com")
	f.Add("example.com", "EXAMPLE.com")
	f.Add("a-b.example.com", "a.b.example.com")
	f.Add("xn--bcher-kva.example", "xn.bcher-kva.example")
	safe := regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	valid := func(d string) bool { return domainRegex.MatchString(strings.ToLower(d)) }
	f.Fuzz(func(t *testing.T, a, b string) {
		if !valid(a) {
			return
		}
		got := SanitizeDomain(a)
		if !safe.MatchString(got) || len(got) > 253 {
			t.Fatalf("SanitizeDomain(%q) = %q, not a safe path segment", a, got)
		}
		if valid(b) && !strings.EqualFold(a, b) && SanitizeDomain(b) == got {
			t.Fatalf("%q and %q share the site name %q", a, b, got)
		}
	})
}
