package ui_test

import (
	"bytes"
	"io"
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

func TestPromptSecretAndConsoleAndProgress(t *testing.T) {
	var promptOut bytes.Buffer
	secret, err := ui.PromptSecret(strings.NewReader("s3cr3t-pass\r\n"), &promptOut, "[sudo] password: ")
	if err != nil || secret != "s3cr3t-pass" {
		t.Fatalf("PromptSecret = %q, err=%v", secret, err)
	}

	var logBuf bytes.Buffer
	con := ui.NewConsole(&logBuf, true)
	if con.Interactive() {
		t.Fatal("expected non-interactive console on bytes.Buffer")
	}
	con.Stepf("Building %s", "image")
	con.Successf("Built %s", "image")
	con.Warnf("Debug %s", "on")
	con.Errorf("Failed %s", "step")
	con.Infof("Detail %s", "line")
	card := con.RenderCard("Status", "active: green")
	if !strings.Contains(logBuf.String(), "==> Building image") || !strings.Contains(card, "=== Status ===") {
		t.Fatalf("unexpected non-TTY console output:\n%s\ncard:\n%s", logBuf.String(), card)
	}

	rep := ui.NewTransferReporter(con, "Streaming image")
	payload := bytes.Repeat([]byte("A"), 4096)
	pr := ui.NewProgressReader(bytes.NewReader(payload), 0, int64(len(payload)), rep.Update)
	copied, err := io.Copy(io.Discard, pr)
	rep.Finish()
	if err != nil || copied != 4096 || pr.Transferred() != 4096 {
		t.Fatalf("ProgressReader copied=%d transferred=%d err=%v", copied, pr.Transferred(), err)
	}
	if !strings.Contains(logBuf.String(), "100%") {
		t.Fatalf("expected 100%% milestone in non-TTY reporter output:\n%s", logBuf.String())
	}

	if ui.FormatBytes(500) != "500 B" ||
		ui.FormatBytes(2048) != "2.0 KiB" ||
		ui.FormatBytes(5*1024*1024) != "5.0 MiB" ||
		ui.FormatBytes(2*1024*1024*1024) != "2.00 GiB" {
		t.Fatal("FormatBytes unit formatting mismatch")
	}
}
