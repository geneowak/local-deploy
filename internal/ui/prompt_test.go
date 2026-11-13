package ui_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/ui"
)

func TestConfirmYesNo(t *testing.T) {
	cases := []struct {
		input string
		want  bool
	}{
		{"y\n", true},
		{" YES \n", true},
		{"n\n", false},
		{"\n", false},
		{"", false},
	}

	for _, tc := range cases {
		var out bytes.Buffer
		got, err := ui.ConfirmYesNo(strings.NewReader(tc.input), &out, "Proceed?")
		if err != nil {
			t.Fatalf("ConfirmYesNo(%q) error: %v", tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("ConfirmYesNo(%q) = %v, want %v", tc.input, got, tc.want)
		}
		if !strings.Contains(out.String(), "Proceed? (y/N): ") {
			t.Fatalf("unexpected prompt output: %q", out.String())
		}
	}
}

func TestConfirmTypedDomain(t *testing.T) {
	var out bytes.Buffer
	ok, err := ui.ConfirmTypedDomain(strings.NewReader("find-mass.com\n"), &out, "WARNING: Destructive action", "find-mass.com")
	if err != nil || !ok {
		t.Fatalf("expected exact domain match to succeed: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(out.String(), "WARNING: Destructive action") {
		t.Fatalf("missing warning banner in output: %q", out.String())
	}

	ok2, err := ui.ConfirmTypedDomain(strings.NewReader("wrong-domain.com\n"), &out, "", "find-mass.com")
	if err != nil || ok2 {
		t.Fatalf("expected mismatched domain to return false: ok=%v err=%v", ok2, err)
	}
}
