package ui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"
)

// ErrAborted reports that the user declined a confirmation.
var ErrAborted = errors.New("aborted")

// ErrNotInteractive reports that a confirmation or secret was needed but no terminal is
// available (or --no-tty is set).
var ErrNotInteractive = errors.New("input needed but not running interactively")

// Prompter asks the user questions. It reads all answers through one buffered reader, so
// consecutive prompts never lose input (M-11), and writes prompts to its own writer,
// normally stderr, so they never mix with command output (M-12).
type Prompter struct {
	mu          sync.Mutex
	in          *bufio.Reader
	file        *os.File // set when input is a terminal, for hidden secret input
	out         io.Writer
	interactive bool
}

// NewPrompter returns a Prompter reading from in and writing prompts to out. When
// interactive is false every prompt fails with ErrNotInteractive.
func NewPrompter(in io.Reader, out io.Writer, interactive bool) *Prompter {
	p := &Prompter{in: bufio.NewReader(in), out: out, interactive: interactive}
	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		p.file = f
	}
	return p
}

// IsTerminal reports whether f is attached to a terminal.
func IsTerminal(f *os.File) bool {
	return f != nil && term.IsTerminal(int(f.Fd()))
}

// Interactive reports whether the Prompter may ask questions.
func (p *Prompter) Interactive() bool { return p.interactive }

// Confirm asks a yes/no question; only "y" or "yes" means yes.
func (p *Prompter) Confirm(question string) (bool, error) {
	answer, err := p.ask(question + " [y/N]: ")
	if err != nil {
		return false, err
	}
	answer = strings.ToLower(answer)
	return answer == "y" || answer == "yes", nil
}

// ConfirmTyped shows warning and asks the user to type expected exactly, for
// destructive operations.
func (p *Prompter) ConfirmTyped(warning, expected string) (bool, error) {
	if !p.interactive {
		return false, ErrNotInteractive
	}
	if warning != "" {
		fmt.Fprintln(p.out, warning)
	}
	answer, err := p.ask(fmt.Sprintf("Type %q to confirm: ", expected))
	return answer == expected, err
}

// Secret asks for a value without echoing it when input is a terminal.
func (p *Prompter) Secret(prompt string) (string, error) {
	if !p.interactive {
		return "", ErrNotInteractive
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprint(p.out, prompt)
	if p.file != nil {
		secret, err := term.ReadPassword(int(p.file.Fd()))
		fmt.Fprintln(p.out)
		if err != nil {
			return "", fmt.Errorf("read secret: %w", err)
		}
		return string(secret), nil
	}
	return p.readLine()
}

func (p *Prompter) ask(prompt string) (string, error) {
	if !p.interactive {
		return "", ErrNotInteractive
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Fprint(p.out, prompt)
	line, err := p.readLine()
	return strings.TrimSpace(line), err
}

func (p *Prompter) readLine() (string, error) {
	line, err := p.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read answer: %w", err)
	}
	if errors.Is(err, io.EOF) && line == "" {
		return "", ErrAborted // input closed: treat as "no"
	}
	return strings.TrimRight(line, "\r\n"), nil
}
