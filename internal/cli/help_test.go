package cli

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// TestHelp_Golden pins the help text of every command, so changes to the command line
// show up in review. Run `go test -update` after an intended change.
func TestHelp_Golden(t *testing.T) {
	commands := []string{"", "setup", "drivers", "check", "init", "deploy", "status", "rollback", "ssl", "logs", "destroy", "cleanup",
		"ci", "ci setup", "ci rotate", "ci list", "ci revoke", "version", "upgrade"}
	for _, cmd := range commands {
		name := strings.ReplaceAll(cmd, " ", "-")
		if name == "" {
			name = "root"
		}
		t.Run(name, func(t *testing.T) {
			ta := newTestApp(t, t.TempDir(), "", nil)
			args := []string{"--help"}
			if cmd != "" {
				args = append(strings.Fields(cmd), "--help")
			}
			if err := ta.Run(t.Context(), args); err != nil {
				t.Fatal(err)
			}
			golden := filepath.Join("testdata", "help", name+".golden")
			if *update {
				if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(golden, ta.out.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v (run go test -update to create it)", err)
			}
			if ta.out.String() != string(want) {
				t.Errorf("help differs from %s (run go test -update and review the diff):\n%s", golden, ta.out.String())
			}
		})
	}
}
