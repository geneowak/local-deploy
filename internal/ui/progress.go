package ui

import (
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/charmbracelet/bubbles/progress"
)

// ProgressCallback receives cumulative transferred bytes and known total bytes (0 if unknown).
type ProgressCallback func(transferred, total int64)

// ProgressReader wraps an io.Reader, counting bytes read and invoking onProgress at a bounded rate.
type ProgressReader struct {
	r           io.Reader
	total       int64
	transferred atomic.Int64
	offset      int64
	onProgress  ProgressCallback

	mu       sync.Mutex
	lastEmit time.Time
	minDelta time.Duration
}

// NewProgressReader creates a ProgressReader starting at initialOffset out of total bytes.
func NewProgressReader(r io.Reader, initialOffset, total int64, onProgress ProgressCallback) *ProgressReader {
	pr := &ProgressReader{
		r:          r,
		total:      total,
		offset:     initialOffset,
		onProgress: onProgress,
		minDelta:   75 * time.Millisecond,
	}
	pr.transferred.Store(initialOffset)
	return pr
}

func (p *ProgressReader) Read(buf []byte) (int, error) {
	n, err := p.r.Read(buf)
	if n > 0 {
		cur := p.transferred.Add(int64(n))
		p.emit(cur, err == io.EOF)
	} else if err == io.EOF {
		p.emit(p.transferred.Load(), true)
	}
	return n, err
}

// Transferred returns total bytes read so far (including any initial resume offset).
func (p *ProgressReader) Transferred() int64 {
	return p.transferred.Load()
}

func (p *ProgressReader) emit(cur int64, force bool) {
	if p.onProgress == nil {
		return
	}
	p.mu.Lock()
	now := time.Now()
	if !force && cur != p.total && !p.lastEmit.IsZero() && now.Sub(p.lastEmit) < p.minDelta {
		p.mu.Unlock()
		return
	}
	p.lastEmit = now
	p.mu.Unlock()

	p.onProgress(cur, p.total)
}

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
