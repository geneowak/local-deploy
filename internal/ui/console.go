// Package ui is the terminal: styled progress output (Console), questions (Prompter),
// transfer progress, and errors that carry a hint. Progress and prompts go to stderr so
// stdout carries only command output.
package ui

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/lipgloss"
	"golang.org/x/term"
)

// Console provides thread-safe terminal output with Lipgloss styling in interactive TTYs
// and clean plain-text output when NoTTY or CI mode is active.
type Console struct {
	mu          sync.Mutex
	out         io.Writer
	interactive bool
	groups      GroupStyle
	openGroup   string   // the open group's name, or ""
	steps       int      // steps started, which name GitLab sections
	warnings    []string // every warning, for the command's result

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

// GroupStyle folds a CI log into one collapsible group per step.
type GroupStyle int

const (
	NoGroups       GroupStyle = iota
	GitHubGroups              // ::group:: workflow commands; warnings become annotations too
	GitLabSections            // collapsible section_start/section_end markers
)

// SetGroups makes each Stepf start a new group of style g, closing the previous one.
func (c *Console) SetGroups(g GroupStyle) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.groups = g
}

// EndGroup closes the open group, if any. Call it once the command ends.
func (c *Console) EndGroup() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.endGroup()
}

func (c *Console) endGroup() {
	switch {
	case c.openGroup == "":
		return
	case c.groups == GitHubGroups:
		fmt.Fprintln(c.out, "::endgroup::")
	case c.groups == GitLabSections:
		fmt.Fprintf(c.out, "\x1b[0Ksection_end:%d:%s\r\x1b[0K\n", time.Now().Unix(), c.openGroup)
	}
	c.openGroup = ""
}

// Warnings returns every warning printed so far.
func (c *Console) Warnings() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.warnings)
}

// GitHubEscape escapes s for a GitHub Actions workflow command (::error::<s>).
func GitHubEscape(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// Mask hides value in the rest of a GitHub Actions log, which shows *** instead. GitLab only
// masks variables that its settings mark as masked, so elsewhere this does nothing.
func (c *Console) Mask(value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.groups == GitHubGroups && value != "" {
		fmt.Fprintf(c.out, "::add-mask::%s\n", GitHubEscape(value))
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
	c.endGroup()
	switch c.groups {
	case GitHubGroups:
		c.openGroup = "step"
		fmt.Fprintf(c.out, "::group::%s\n", GitHubEscape(msg))
		return
	case GitLabSections:
		c.steps++
		c.openGroup = fmt.Sprintf("local_deploy_step_%d", c.steps)
		fmt.Fprintf(c.out, "\x1b[0Ksection_start:%d:%s\r\x1b[0K==> %s\n", time.Now().Unix(), c.openGroup, msg)
		return
	}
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
	c.warnings = append(c.warnings, msg)
	if c.groups == GitHubGroups {
		fmt.Fprintf(c.out, "::warning::%s\n", GitHubEscape(msg))
		return
	}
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
