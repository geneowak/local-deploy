package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/remote"
	"github.com/geneowak/local-deploy/internal/ui"
)

// Exit codes. They are stable, since pipelines branch on them; exitCodeDocs describes them
// and is the README's table (see TestReadmeExitCodes).
const (
	exitOK = iota
	exitError
	exitUsage
	exitLocked
	exitPreflight
	exitRelease
	exitFollowUp
	exitRefused
)

// exitCodeDocs describes each exit code; the index is the code.
var exitCodeDocs = []string{
	exitOK:        "Success",
	exitError:     "Any other error, such as a failed SSH connection or build",
	exitUsage:     "The command line or the env file is wrong",
	exitLocked:    "Another operation held the site's lock past `--lock-timeout`",
	exitPreflight: "A pre-flight check failed; nothing changed",
	exitRelease:   "The new release failed and was undone; the live release kept serving",
	exitFollowUp:  "The release is live, but steps after the switch failed; the error lists commands to retry them",
	exitRefused:   "Refused: by a rule (rollback policy, CI rules) or a declined confirmation",
}

// usageError marks a mistake in the command line or the env file.
type usageError struct{ error }

func (e usageError) Unwrap() error { return e.error }

// exitCode maps err to the process exit code.
func exitCode(err error) int {
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, new(usageError)):
		return exitUsage
	case errors.Is(err, remote.ErrLockHeld):
		return exitLocked
	case errors.Is(err, deploy.ErrPreflight):
		return exitPreflight
	case errors.Is(err, deploy.ErrRelease):
		return exitRelease
	case errors.Is(err, deploy.ErrFollowUp):
		return exitFollowUp
	case errors.Is(err, deploy.ErrPolicy), errors.Is(err, ui.ErrAborted), errors.Is(err, ui.ErrNotInteractive):
		return exitRefused
	}
	return exitError
}

// Main runs the command line args (without the program name), reports a failure on Err
// and returns the process exit code.
func (a *App) Main(ctx context.Context, args []string) int {
	err := a.Run(ctx, args)
	if err != nil {
		fmt.Fprintln(a.Err, "error:", err)
		if hint := ui.Hint(err); hint != "" {
			fmt.Fprintln(a.Err, "hint:", hint)
		}
	}
	return exitCode(err)
}
