// Package ui is the terminal: styled progress output (Console), questions (Prompter),
// transfer progress, and errors that carry a hint. Progress and prompts go to stderr so
// stdout carries only command output.
package ui

import (
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"
)

// Console provides thread-safe terminal output with Lipgloss styling in interactive TTYs
// and clean plain-text output when NoTTY or CI mode is active.
type Console struct {
	mu          sync.Mutex
	out         io.Writer
	interactive bool

	titleStyle   lipgloss.Style
	stepStyle    lipgloss.Style
	successStyle lipgloss.Style
	warnStyle    lipgloss.Style
	errorStyle   lipgloss.Style
	mutedStyle   lipgloss.Style
	cardStyle    lipgloss.Style
}

// NewConsole creates a Console targeting out. When forceNoTTY is false, interactive styling
// is enabled automatically only if out is attached to a real terminal file descriptor.
func NewConsole(out io.Writer, forceNoTTY bool) *Console {
	if out == nil {
		out = os.Stdout
	}
	interactive := !forceNoTTY && isTerminalWriter(out)

	return &Console{
		out:          out,
		interactive:  interactive,
		titleStyle:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("39")),
		stepStyle:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("86")),
		successStyle: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42")),
		warnStyle:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("214")),
		errorStyle:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("196")),
		mutedStyle:   lipgloss.NewStyle().Foreground(lipgloss.Color("245")),
		cardStyle:    lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("63")).Padding(0, 1),
	}
}

// Interactive reports whether TTY animations and ANSI styling are active.
func (c *Console) Interactive() bool {
	return c.interactive
}

// Writer returns the underlying io.Writer.
func (c *Console) Writer() io.Writer {
	return c.out
}

func (c *Console) Stepf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interactive {
		fmt.Fprintf(c.out, "%s %s\n", c.stepStyle.Render("==>"), msg)
		return
	}
	fmt.Fprintf(c.out, "==> %s\n", msg)
}

func (c *Console) Successf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interactive {
		fmt.Fprintf(c.out, "%s %s\n", c.successStyle.Render("[OK]"), msg)
		return
	}
	fmt.Fprintf(c.out, "[OK] %s\n", msg)
}

func (c *Console) Warnf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interactive {
		fmt.Fprintf(c.out, "%s %s\n", c.warnStyle.Render("[WARN]"), msg)
		return
	}
	fmt.Fprintf(c.out, "[WARN] %s\n", msg)
}

func (c *Console) Errorf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interactive {
		fmt.Fprintf(c.out, "%s %s\n", c.errorStyle.Render("[ERR]"), msg)
		return
	}
	fmt.Fprintf(c.out, "[ERR] %s\n", msg)
}

func (c *Console) Infof(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interactive {
		fmt.Fprintf(c.out, "    %s\n", c.mutedStyle.Render(msg))
		return
	}
	fmt.Fprintf(c.out, "    %s\n", msg)
}

// RenderCard formats a titled status block using a Lipgloss rounded border in TTY mode
// or clean ASCII framing in CI/non-TTY mode.
func (c *Console) RenderCard(title, body string) string {
	if c.interactive {
		header := c.titleStyle.Render(title)
		return c.cardStyle.Render(header + "\n" + body)
	}
	return fmt.Sprintf("=== %s ===\n%s", title, body)
}

func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(f.Fd()))
}
