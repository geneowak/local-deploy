package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureGitignoreDeployRules_CreatesWhenMissing(t *testing.T) {
	dir := t.TempDir()

	changed, err := EnsureGitignoreDeployRules(dir)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !changed {
		t.Fatal("expected changed=true when creating .gitignore")
	}

	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	wIdx := strings.Index(content, ".env.deploy*")
	eIdx := strings.Index(content, "!.env.deploy.example")
	if wIdx == -1 || eIdx == -1 || eIdx <= wIdx {
		t.Fatalf("unexpected .gitignore content:\n%s", content)
	}

	// Second run must be idempotent.
	changed2, err := EnsureGitignoreDeployRules(dir)
	if err != nil {
		t.Fatalf("second run error: %v", err)
	}
	if changed2 {
		t.Fatal("expected changed=false on idempotent second run")
	}
}

func TestEnsureGitignoreDeployRules_AppendsToExistingWithoutNewline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitignore")
	if err := os.WriteFile(path, []byte("node_modules/\nvendor/"), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := EnsureGitignoreDeployRules(dir)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	if !strings.HasPrefix(content, "node_modules/\nvendor/\n") {
		t.Fatalf("existing entries corrupted:\n%s", content)
	}
	if !strings.Contains(content, ".env.deploy*\n!.env.deploy.example\n") {
		t.Fatalf("deploy rules not appended cleanly:\n%s", content)
	}
}

func TestEnsureGitignoreDeployRules_RepairsInvertedOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".gitignore")
	// Inverted order would cause git to ignore .env.deploy.example!
	if err := os.WriteFile(path, []byte("!.env.deploy.example\n.env.deploy*\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	changed, err := EnsureGitignoreDeployRules(dir)
	if err != nil || !changed {
		t.Fatalf("expected inverted order repair, got changed=%v err=%v", changed, err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	content := string(data)
	lastWildcard := strings.LastIndex(content, ".env.deploy*")
	lastNegation := strings.LastIndex(content, "!.env.deploy.example")
	if lastNegation <= lastWildcard {
		t.Fatalf("negation rule must appear after wildcard:\n%s", content)
	}
}
