// Package setup copies a driver's scaffold (Dockerfile, .dockerignore, compose file and
// .env.deploy.example) into a project, and adds the .gitignore rules that keep env files
// out of git. It refuses to replace existing files unless asked to.
package setup

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/ui"
)

// Options configures a `local-deploy <app> setup` scaffolding run.
type Options struct {
	Driver           *driver.Driver
	ProjectDir       string
	Force            bool
	WithNginx        bool   // also copy the driver's nginx templates, for editing
	NginxTemplateDir string // where WithNginx copies them; default .deploy/nginx
	ConfirmOverwrite func(conflicts []string) (bool, error)
}

// Result reports the files written and whether .gitignore was created or updated.
type Result struct {
	WrittenFiles     []string
	GitignoreUpdated bool
}

type plannedFile struct {
	relPath string
	absPath string
	data    []byte
	perm    os.FileMode
}

// Run scaffolds reference deployment files for opts.Driver into opts.ProjectDir.
// Without Force, any existing target file aborts immediately before writing anything.
// With Force, conflicting files require explicit confirmation via opts.ConfirmOverwrite.
func Run(opts Options) (Result, error) {
	if opts.Driver == nil {
		return Result{}, errors.New("setup driver is required")
	}
	if strings.TrimSpace(opts.ProjectDir) == "" {
		return Result{}, errors.New("project directory is required")
	}
	nginxDir := strings.TrimSpace(opts.NginxTemplateDir)
	if nginxDir == "" {
		nginxDir = config.DefaultNginxTemplateDir
	}
	planned, err := collectFiles(opts.Driver.Scaffold, "", opts.ProjectDir)
	if err != nil {
		return Result{}, fmt.Errorf("collect %s scaffold files: %w", opts.Driver.Name, err)
	}

	if opts.WithNginx {
		nginxFiles, err := collectFiles(opts.Driver.Templates, filepath.ToSlash(nginxDir), opts.ProjectDir)
		if err != nil {
			return Result{}, fmt.Errorf("collect %s nginx templates: %w", opts.Driver.Name, err)
		}
		planned = append(planned, nginxFiles...)
	}

	sort.Slice(planned, func(i, j int) bool {
		return planned[i].relPath < planned[j].relPath
	})

	var conflicts []string
	for _, f := range planned {
		if _, err := os.Stat(f.absPath); err == nil {
			conflicts = append(conflicts, f.relPath)
		} else if !errors.Is(err, os.ErrNotExist) {
			return Result{}, fmt.Errorf("stat %q: %w", f.relPath, err)
		}
	}

	if len(conflicts) > 0 {
		if !opts.Force {
			return Result{}, fmt.Errorf(
				"refusing to overwrite existing file(s): %s (re-run with --force to confirm overwriting)",
				strings.Join(conflicts, ", "),
			)
		}
		if opts.ConfirmOverwrite == nil {
			return Result{}, errors.New("cannot overwrite conflicting files without an interactive confirmation handler")
		}
		ok, err := opts.ConfirmOverwrite(conflicts)
		if err != nil {
			return Result{}, fmt.Errorf("confirm overwrite: %w", err)
		}
		if !ok {
			return Result{}, ui.ErrAborted
		}
	}

	written := make([]string, 0, len(planned))
	for _, f := range planned {
		if err := os.MkdirAll(filepath.Dir(f.absPath), 0o755); err != nil {
			return Result{}, fmt.Errorf("create directory for %q: %w", f.relPath, err)
		}
		if err := os.WriteFile(f.absPath, f.data, f.perm); err != nil {
			return Result{}, fmt.Errorf("write %q: %w", f.relPath, err)
		}
		// Explicitly chmod in case the file already existed with narrower permissions.
		if err := os.Chmod(f.absPath, f.perm); err != nil {
			return Result{}, fmt.Errorf("chmod %q: %w", f.relPath, err)
		}
		written = append(written, f.relPath)
	}

	gitignoreUpdated, err := config.EnsureGitignoreDeployRules(opts.ProjectDir)
	if err != nil {
		return Result{}, fmt.Errorf("update .gitignore: %w", err)
	}

	return Result{
		WrittenFiles:     written,
		GitignoreUpdated: gitignoreUpdated,
	}, nil
}

func collectFiles(srcFS fs.FS, destPrefix, projectDir string) ([]plannedFile, error) {
	var files []plannedFile
	err := fs.WalkDir(srcFS, ".", func(entryPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}

		data, err := fs.ReadFile(srcFS, entryPath)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}

		relSlash := entryPath
		if destPrefix != "" {
			relSlash = path.Join(destPrefix, entryPath)
		}
		relOS := filepath.FromSlash(relSlash)

		perm := os.FileMode(0o644)
		// Go's embed.FS reports 0444 for all embedded files, so scripts starting with a shebang
		// (`#!`) or carrying an executable bit in custom fs.FS implementations get 0755.
		if info.Mode()&0o111 != 0 || hasShebang(data) {
			perm = 0o755
		}

		files = append(files, plannedFile{
			relPath: relSlash,
			absPath: filepath.Join(projectDir, relOS),
			data:    data,
			perm:    perm,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

func hasShebang(data []byte) bool {
	return bytes.HasPrefix(data, []byte("#!"))
}
