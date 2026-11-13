package ui

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// ErrAborted indicates an interactive confirmation prompt was declined by the user.
var ErrAborted = errors.New("operation aborted by user")

// ConfirmYesNo writes prompt to out and reads a single line from in.
// Only "y" or "yes" (case-insensitive) returns true; EOF without newline is also handled cleanly.
func ConfirmYesNo(in io.Reader, out io.Writer, prompt string) (bool, error) {
	if _, err := fmt.Fprintf(out, "%s (y/N): ", prompt); err != nil {
		return false, fmt.Errorf("write confirmation prompt: %w", err)
	}

	line, err := readLine(in)
	if err != nil {
		return false, fmt.Errorf("read confirmation input: %w", err)
	}

	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

// ConfirmTypedDomain displays warningText, asks the user to type expectedDomain verbatim,
// and returns true only on an exact match.
func ConfirmTypedDomain(in io.Reader, out io.Writer, warningText, expectedDomain string) (bool, error) {
	if warningText != "" {
		if _, err := fmt.Fprintln(out, warningText); err != nil {
			return false, fmt.Errorf("write warning banner: %w", err)
		}
	}
	if _, err := fmt.Fprintf(out, "Type %q to confirm: ", expectedDomain); err != nil {
		return false, fmt.Errorf("write domain prompt: %w", err)
	}

	line, err := readLine(in)
	if err != nil {
		return false, fmt.Errorf("read domain confirmation: %w", err)
	}

	return strings.TrimSpace(line) == expectedDomain, nil
}

// PromptSecret prompts for a sensitive value (such as a sudo password or SSH key passphrase)
// without echoing characters when in is a real terminal file descriptor.
func PromptSecret(in io.Reader, out io.Writer, prompt string) (string, error) {
	if _, err := fmt.Fprint(out, prompt); err != nil {
		return "", fmt.Errorf("write secret prompt: %w", err)
	}

	if f, ok := in.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		secretBytes, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(out)
		if err != nil {
			return "", fmt.Errorf("read terminal secret: %w", err)
		}
		return string(secretBytes), nil
	}

	line, err := readLine(in)
	if err != nil {
		return "", fmt.Errorf("read secret input: %w", err)
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func readLine(r io.Reader) (string, error) {
	br := bufio.NewReader(r)
	line, err := br.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if errors.Is(err, io.EOF) && len(line) == 0 {
		return "", nil
	}
	return line, nil
}
