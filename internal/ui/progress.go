package ui

import (
	"fmt"
	"io"
	"sync"

	"github.com/charmbracelet/bubbles/progress"
)

// TransferReporter renders transfer progress using a Charm Bubbles gradient bar in TTY mode
// or clean 25% milestone lines in non-TTY / CI mode.
type TransferReporter struct {
	mu            sync.Mutex
	out           io.Writer
	label         string
	interactive   bool
	bar           progress.Model
	nextMilestone int
	finished      bool
}

// NewTransferReporter creates a TransferReporter bound to console.
func NewTransferReporter(console *Console, label string) *TransferReporter {
	if console == nil {
		console = NewConsole(nil, true)
	}
	return &TransferReporter{
		out:           console.Writer(),
		label:         label,
		interactive:   console.Interactive(),
		bar:           progress.New(progress.WithDefaultGradient(), progress.WithWidth(32)),
		nextMilestone: 25,
	}
}

// Update records progress and renders either an in-place TTY bar or non-TTY milestone logs.
func (t *TransferReporter) Update(transferred, total int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished {
		return
	}

	if total <= 0 {
		if t.interactive {
			fmt.Fprintf(t.out, "\r    %s: %s", t.label, FormatBytes(transferred))
		}
		return
	}

	ratio := float64(transferred) / float64(total)
	if ratio > 1 {
		ratio = 1
	}

	if t.interactive {
		fmt.Fprintf(t.out, "\r    %s %s (%s / %s)", t.label, t.bar.ViewAs(ratio), FormatBytes(transferred), FormatBytes(total))
		return
	}

	pct := int(ratio * 100)
	for pct >= t.nextMilestone && t.nextMilestone <= 100 {
		fmt.Fprintf(t.out, "    %s: %d%% (%s / %s)\n", t.label, pct, FormatBytes(transferred), FormatBytes(total))
		t.nextMilestone += 25
	}
}

// Finish completes the progress line cleanly.
func (t *TransferReporter) Finish() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished {
		return
	}
	t.finished = true
	if t.interactive {
		fmt.Fprintln(t.out)
	}
}

// FormatBytes formats a byte count into human-readable MiB / GiB / KiB units.
func FormatBytes(b int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
		gib = 1024 * mib
	)
	switch {
	case b >= gib:
		return fmt.Sprintf("%.2f GiB", float64(b)/float64(gib))
	case b >= mib:
		return fmt.Sprintf("%.1f MiB", float64(b)/float64(mib))
	case b >= kib:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kib))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
