package docker

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

// IgnoreFile returns the ignore file `docker build` applies to contextDir: BuildKit's
// <Dockerfile>.dockerignore next to the Dockerfile when it exists, else .dockerignore in
// the context. It returns "" when there is neither.
func IgnoreFile(contextDir, dockerfile string) string {
	for _, name := range []string{
		filepath.Join(contextDir, filepath.FromSlash(dockerfile)+".dockerignore"),
		filepath.Join(contextDir, ".dockerignore"),
	} {
		if info, err := os.Stat(name); err == nil && info.Mode().IsRegular() {
			return name
		}
	}
	return ""
}

// SentToBuild returns the files among names (slash-separated, relative to contextDir) that
// `docker build` would send to the builder, using the same matcher as Docker.
func SentToBuild(contextDir, dockerfile string, names []string) ([]string, error) {
	var patterns []string
	if file := IgnoreFile(contextDir, dockerfile); file != "" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if patterns, err = ignorefile.ReadAll(f); err != nil {
			return nil, fmt.Errorf("read %s: %w", filepath.Base(file), err)
		}
	}
	pm, err := patternmatcher.New(patterns)
	if err != nil {
		return nil, fmt.Errorf("parse .dockerignore: %w", err)
	}
	var sent []string
	for _, name := range names {
		ignored, err := pm.MatchesOrParentMatches(filepath.FromSlash(name))
		if err != nil {
			return nil, err
		}
		if !ignored {
			sent = append(sent, name)
		}
	}
	return sent, nil
}

// ErrSecretsInContext reports env files that would be copied into the build context.
var ErrSecretsInContext = errors.New("env files would be sent to docker build")

// CheckContext fails with ErrSecretsInContext if any file in contextDir whose name matches
// one of globs (for example ".env.deploy*") is not excluded by the ignore file. Such files
// end up in image layers via `COPY . .`, readable by anyone who can pull the image (C-01).
func CheckContext(contextDir, dockerfile string, globs ...string) error {
	var names []string
	for _, g := range globs {
		matches, err := fs.Glob(os.DirFS(contextDir), g)
		if err != nil {
			return err
		}
		names = append(names, matches...)
	}
	if len(names) == 0 {
		return nil
	}
	sent, err := SentToBuild(contextDir, dockerfile, names)
	if err != nil {
		return err
	}
	if len(sent) > 0 {
		return fmt.Errorf("%w: %v", ErrSecretsInContext, sent)
	}
	return nil
}
