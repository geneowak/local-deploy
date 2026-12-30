package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/ui"
)

// jsonCommands are the commands that --output json supports: those that act on a site.
// The others print text that is their result.
var jsonCommands = []string{"check", "init", "deploy", "status", "rollback", "ssl", "destroy", "cleanup", "ci setup", "ci rotate", "ci list", "ci revoke"}

// result is what a command reports when it ends. --output json prints it on
// stdout; in GitHub Actions it is also the job summary.
type result struct {
	Command    string               `json:"command"`
	OK         bool                 `json:"ok"`
	ExitCode   int                  `json:"exit_code"`
	Error      string               `json:"error,omitempty"`
	Hint       string               `json:"hint,omitempty"`
	Domain     string               `json:"domain,omitempty"`
	Release    *liveRelease         `json:"release,omitempty"` // after deploy and rollback
	Status     *deploy.StatusReport `json:"status,omitempty"`  // from status
	CI         *ciReport            `json:"ci,omitempty"`      // from the ci commands
	Warnings   []string             `json:"warnings"`
	DurationMS int64                `json:"duration_ms"`
}

// liveRelease is the release that a deploy or rollback left serving.
type liveRelease struct {
	Slot          deploy.Slot `json:"slot"`
	Image         string      `json:"image"`
	PreviousImage string      `json:"previous_image,omitempty"`
	*deploy.Release
}

// Main runs the command line args (without the program name), reports how it ended and
// returns the process exit code.
func (a *App) Main(ctx context.Context, args []string) int {
	start := a.Now()
	inv, err := a.execute(ctx, args)
	code := exitCode(err)
	inv.report(err, code, a.Now().Sub(start))
	inv.noticeUpdate()
	return code
}

// report prints err with its hint to Err, then the result: as JSON on Out with
// --output json, and as the job summary in GitHub Actions.
func (inv *invocation) report(err error, code int, took time.Duration) {
	if err != nil {
		inv.hideDialed(err)
		if inv.ci == "github" {
			fmt.Fprintf(inv.Err, "::error::%s\n", ui.GitHubEscape(err.Error())) // also an annotation
		} else {
			fmt.Fprintln(inv.Err, "error:", err)
		}
		if hint := ui.Hint(err); hint != "" {
			fmt.Fprintln(inv.Err, "hint:", hint)
		}
	}
	r := inv.result(err, code, took)
	if inv.output == "json" {
		enc := json.NewEncoder(inv.Out)
		enc.SetIndent("", "  ")
		if err := enc.Encode(r); err != nil {
			fmt.Fprintln(inv.Err, "error: write the JSON result:", err)
		}
	}
	if summary, _ := inv.LookupEnv("GITHUB_STEP_SUMMARY"); inv.ci == "github" && summary != "" && r.Domain != "" {
		if err := appendFile(summary, r.markdown()); err != nil {
			fmt.Fprintln(inv.Err, "warning: write the job summary:", err)
		}
	}
}

func (inv *invocation) result(err error, code int, took time.Duration) result {
	r := result{
		Command:    inv.command,
		OK:         err == nil,
		ExitCode:   code,
		Domain:     inv.domain,
		Status:     inv.status,
		CI:         inv.ciReport,
		Warnings:   []string{},
		DurationMS: took.Milliseconds(),
	}
	if err != nil {
		r.Error, r.Hint = err.Error(), ui.Hint(err)
	}
	if inv.con != nil {
		r.Warnings = append(r.Warnings, inv.con.Warnings()...)
	}
	if st := inv.live; st != nil && st.ActiveImage != "" {
		r.Release = &liveRelease{Slot: st.ActiveSlot, Image: st.ActiveImage, PreviousImage: st.PreviousImage, Release: st.Release}
	}
	return r
}

// markdown renders r for the GitHub job summary.
func (r result) markdown() string {
	var b strings.Builder
	if r.OK {
		fmt.Fprintf(&b, "### ✅ `local-deploy %s`: %s\n\n", r.Command, r.Domain)
	} else {
		fmt.Fprintf(&b, "### ❌ `local-deploy %s` failed (exit code %d): %s\n\n", r.Command, r.ExitCode, r.Domain)
		fmt.Fprintf(&b, "```text\n%s\n```\n\n", r.Error)
		if r.Hint != "" {
			fmt.Fprintf(&b, "**Hint:** %s\n\n", r.Hint)
		}
	}
	rows := [][2]string{}
	if rel := r.Release; rel != nil {
		rows = append(rows, [2]string{"Live release", fmt.Sprintf("`%s` on %s", rel.Image, rel.Slot)})
		if rel.Release != nil && rel.Commit != "" {
			commit := rel.Commit[:min(12, len(rel.Commit))]
			if rel.Ref != "" {
				commit = rel.Ref + "@" + commit
			}
			rows = append(rows, [2]string{"Commit", "`" + commit + "`"})
		}
	}
	rows = append(rows, [2]string{"Duration", (time.Duration(r.DurationMS) * time.Millisecond).Round(100 * time.Millisecond).String()})
	b.WriteString("| | |\n| :--- | :--- |\n")
	for _, row := range rows {
		fmt.Fprintf(&b, "| %s | %s |\n", row[0], strings.ReplaceAll(row[1], "|", `\|`))
	}
	if len(r.Warnings) > 0 {
		b.WriteString("\n**Warnings**\n\n")
		for _, w := range r.Warnings {
			fmt.Fprintf(&b, "- %s\n", strings.ReplaceAll(w, "\n", " "))
		}
	}
	b.WriteString("\n")
	return b.String()
}

func appendFile(name, content string) error {
	f, err := os.OpenFile(name, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(content)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
