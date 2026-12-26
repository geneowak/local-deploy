package ui_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/ui"
)

func TestPrompter_SharesOneReader(t *testing.T) {
	// Several answers arrive in one read; a fresh reader per prompt would drop the rest.
	var out bytes.Buffer
	p := ui.NewPrompter(t.Context(), strings.NewReader("yes\nexample.com\nhunter2\r\nNo\n"), &out, true)

	if ok, err := p.Confirm("Deploy?"); err != nil || !ok {
		t.Fatalf("Confirm = %v, %v", ok, err)
	}
	if ok, err := p.ConfirmTyped("This deletes everything.", "example.com"); err != nil || !ok {
		t.Fatalf("ConfirmTyped = %v, %v", ok, err)
	}
	if s, err := p.Secret("[sudo] password: "); err != nil || s != "hunter2" {
		t.Fatalf("Secret = %q, %v", s, err)
	}
	if ok, err := p.Confirm("Again?"); err != nil || ok {
		t.Fatalf("Confirm(No) = %v, %v", ok, err)
	}
	if _, err := p.Confirm("After EOF?"); !errors.Is(err, ui.ErrAborted) {
		t.Fatalf("Confirm at EOF = %v, want ErrAborted", err)
	}
	for _, want := range []string{"Deploy? [y/N]: ", "This deletes everything.\n", `Type "example.com" to confirm: `, "[sudo] password: "} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("prompt output lacks %q:\n%s", want, out.String())
		}
	}
	if !p.Interactive() {
		t.Fatal("Interactive() = false")
	}
}

func TestPrompter_TypedMismatch(t *testing.T) {
	p := ui.NewPrompter(t.Context(), strings.NewReader("example.org\n"), &bytes.Buffer{}, true)
	if ok, err := p.ConfirmTyped("", "example.com"); err != nil || ok {
		t.Fatalf("ConfirmTyped mismatch = %v, %v", ok, err)
	}
}

func TestPrompter_NotInteractive(t *testing.T) {
	var out bytes.Buffer
	p := ui.NewPrompter(t.Context(), strings.NewReader("y\n"), &out, false)
	if _, err := p.Confirm("Deploy?"); !errors.Is(err, ui.ErrNotInteractive) {
		t.Fatalf("Confirm = %v", err)
	}
	if _, err := p.ConfirmTyped("warn", "x"); !errors.Is(err, ui.ErrNotInteractive) {
		t.Fatalf("ConfirmTyped = %v", err)
	}
	if _, err := p.Secret("pw: "); !errors.Is(err, ui.ErrNotInteractive) {
		t.Fatalf("Secret = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("a non-interactive prompter printed %q", out.String())
	}
	if ui.IsTerminal(nil) {
		t.Fatal("IsTerminal(nil) = true")
	}
}

func TestConsoleAndProgress(t *testing.T) {
	var logBuf bytes.Buffer
	con := ui.NewConsole(&logBuf, true)
	if con.Interactive() {
		t.Fatal("expected a non-interactive console on bytes.Buffer")
	}
	con.Stepf("Building %s", "image")
	con.Successf("Built %s", "image")
	con.Warnf("Debug %s", "on")
	con.Errorf("Failed %s", "step")
	con.Infof("Detail %s", "line")
	card := con.RenderCard("Status", "active: green")
	if !strings.Contains(logBuf.String(), "==> Building image") || !strings.Contains(card, "=== Status ===") {
		t.Fatalf("unexpected console output:\n%s\ncard:\n%s", logBuf.String(), card)
	}

	rep := ui.NewTransferReporter(con, "Uploading image")
	for _, sent := range []int64{1024, 2048, 3072, 4096} {
		rep.Update(sent, 4096)
	}
	rep.Finish()
	if !strings.Contains(logBuf.String(), "Uploading image: 100%") {
		t.Fatalf("expected a 100%% milestone:\n%s", logBuf.String())
	}

	if ui.FormatBytes(500) != "500 B" || ui.FormatBytes(2048) != "2.0 KiB" ||
		ui.FormatBytes(5*1024*1024) != "5.0 MiB" || ui.FormatBytes(2*1024*1024*1024) != "2.00 GiB" {
		t.Fatal("FormatBytes mismatch")
	}
}

func TestPrompter_Interrupted(t *testing.T) {
	in, _ := io.Pipe() // never answers
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	p := ui.NewPrompter(ctx, in, &bytes.Buffer{}, true)
	for range 2 {
		if _, err := p.Confirm("Deploy?"); !errors.Is(err, ui.ErrAborted) {
			t.Fatalf("Confirm = %v, want ErrAborted", err)
		}
	}
}
