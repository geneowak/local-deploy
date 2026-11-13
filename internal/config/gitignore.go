package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	gitignoreDeployWildcard = ".env.deploy*"
	gitignoreDeployExample  = "!.env.deploy.example"
)

// EnsureGitignoreDeployRules creates .gitignore if missing and ensures both `.env.deploy*`
// and `!.env.deploy.example` are present (with the negation rule placed after the wildcard rule).
// Returns changed=true only when the file was created or modified.
func EnsureGitignoreDeployRules(projectDir string) (bool, error) {
	gitignorePath := filepath.Join(projectDir, ".gitignore")
	existingBytes, err := os.ReadFile(gitignorePath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("read %q: %w", gitignorePath, err)
	}

	content := strings.ReplaceAll(string(existingBytes), "\r\n", "\n")
	lines := strings.Split(content, "\n")

	wildcardIdx := -1
	exampleIdx := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == gitignoreDeployWildcard && wildcardIdx == -1 {
			wildcardIdx = i
		}
		if trimmed == gitignoreDeployExample {
			exampleIdx = i
		}
	}

	// Already configured in valid order (`!.env.deploy.example` after `.env.deploy*`).
	if wildcardIdx != -1 && exampleIdx > wildcardIdx {
		return false, nil
	}

	var b strings.Builder
	b.WriteString(content)
	if len(content) > 0 && !strings.HasSuffix(content, "\n") {
		b.WriteByte('\n')
	}

	// If `!.env.deploy.example` appeared before `.env.deploy*`, git would re-ignore `.env.deploy.example`,
	// so we append the missing rules in the proper order at the end.
	if wildcardIdx == -1 && len(strings.TrimSpace(content)) > 0 {
		b.WriteString("\n# local-deploy environment secrets\n")
	} else if wildcardIdx == -1 {
		b.WriteString("# local-deploy environment secrets\n")
	}

	if wildcardIdx == -1 {
		b.WriteString(gitignoreDeployWildcard + "\n")
	}
	if exampleIdx == -1 || exampleIdx < wildcardIdx || wildcardIdx == -1 {
		b.WriteString(gitignoreDeployExample + "\n")
	}

	updated := b.String()
	if err := os.WriteFile(gitignorePath, []byte(updated), 0o644); err != nil {
		return false, fmt.Errorf("write %q: %w", gitignorePath, err)
	}
	return true, nil
}
