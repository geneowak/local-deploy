package deploy

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
)

// Origin says where a command runs from: the project's git commit, and the CI run or the
// person that started it (CI-08). The cli fills it in; every field is optional.
type Origin struct {
	Commit     string `json:"commit,omitempty"`      // full git commit SHA
	Ref        string `json:"ref,omitempty"`         // branch or tag
	Dirty      bool   `json:"dirty,omitempty"`       // the work tree had uncommitted changes
	CIProvider string `json:"ci_provider,omitempty"` // github, gitlab or ci; empty when run locally
	CIRunURL   string `json:"ci_run_url,omitempty"`
	Actor      string `json:"actor,omitempty"` // the CI user, or the local login
}

// Release records how the live (or previous) release was deployed, in state.json.
type Release struct {
	Origin
	DeployedAt time.Time `json:"deployed_at"`
}

// HistoryEntry is one line of the site's history.jsonl: a deploy, rollback or destroy.
type HistoryEntry struct {
	Time   time.Time `json:"time"`
	Action string    `json:"action"`
	Image  string    `json:"image,omitempty"` // the release live afterwards
	Slot   Slot      `json:"slot,omitempty"`
	Origin           // of the command: who ran it; for deploys, also from which commit
}

// historyFile is append-only: one JSON object per line.
const historyFile = "history.jsonl"

// imageTag is the tag of a release built at t: <yyyymmdd-hhmmss>, then -<short commit>
// for a clean git checkout, or -dirty for one with uncommitted changes.
func imageTag(t time.Time, o Origin) string {
	tag := t.UTC().Format("20060102-150405")
	switch {
	case o.Dirty:
		tag += "-dirty"
	case len(o.Commit) >= 7:
		tag += "-" + o.Commit[:7]
	}
	return tag
}

// appendHistory adds e to the site's history. A failure is only a warning: the history
// documents the site; it does not drive it.
func appendHistory(ctx context.Context, d Deps, siteDir string, e HistoryEntry) {
	line, err := json.Marshal(e)
	if err == nil {
		_, err = d.Host.Run(ctx, fmt.Sprintf("printf '%%s\\n' %s >> %s", quote(string(line)), quote(path.Join(siteDir, historyFile))))
	}
	if err != nil {
		d.Console.Warnf("Could not record the %s in %s: %v", e.Action, historyFile, err)
	}
}

// recentHistory returns the site's last n history entries, oldest first. Unreadable
// lines are skipped.
func recentHistory(ctx context.Context, h Host, siteDir string, n int) []HistoryEntry {
	out, err := h.Run(ctx, fmt.Sprintf("tail -n %d %s 2>/dev/null || true", n, quote(path.Join(siteDir, historyFile))))
	if err != nil {
		return nil
	}
	var entries []HistoryEntry
	for line := range strings.Lines(out) {
		var e HistoryEntry
		if json.Unmarshal([]byte(line), &e) == nil && e.Action != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

// runBy is the part of o that describes who ran a command, without the commit, for
// commands that do not ship the local checkout, like rollback.
func runBy(o Origin) Origin {
	return Origin{CIProvider: o.CIProvider, CIRunURL: o.CIRunURL, Actor: o.Actor}
}
