package main

import (
	"go/build"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/geneowak/local-deploy/"

// layers lists, for each internal package, the internal packages its non-test code may
// import. It keeps the low-level packages free of configuration, terminal and driver
// knowledge, so each can be understood and tested alone (see docs/architecture.md).
var layers = map[string][]string{
	"cli":               {"ci", "compose", "config", "deploy", "docker", "driver", "drivers", "proxy", "remote", "selfupdate", "setup", "ui"},
	"deploy":            {"ci", "compose", "config", "docker", "driver", "helper", "proxy", "ui"},
	"setup":             {"config", "driver", "ui"},
	"driver/drivertest": {"compose", "config", "docker", "driver", "proxy"},
	"drivers":           {"driver", "drivers/generic", "drivers/golang", "drivers/hugo", "drivers/laravel", "drivers/spa"},
	"drivers/generic":   {"driver"},
	"drivers/golang":    {"driver"},
	"drivers/hugo":      {"driver"},
	"drivers/laravel":   {"driver"},
	"drivers/spa":       {"driver"},
	"config":            {},
	"ci":                {"config"},
	"ui":                {},
	"compose":           {},
	"docker":            {},
	"proxy":             {"helper"},
	"remote":            {"helper"},
	"helper":            {},
	"selfupdate":        {},
	"driver":            {}, // and the standard library only: drivers depend on nothing else
}

func TestImportLayers(t *testing.T) {
	err := filepath.WalkDir("internal", func(dir string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return err
		}
		pkg, err := build.Default.ImportDir(dir, 0)
		if _, noGo := err.(*build.NoGoError); noGo {
			return nil
		}
		if err != nil {
			return err
		}
		name := strings.TrimPrefix(filepath.ToSlash(dir), "internal/")
		allowed, known := layers[name]
		if !known {
			t.Errorf("internal/%s is not in the layers table of architecture_test.go: decide what it may import", name)
			return nil
		}
		for _, imp := range pkg.Imports {
			if dep, ok := strings.CutPrefix(imp, module+"internal/"); ok {
				if !slices.Contains(allowed, dep) {
					t.Errorf("internal/%s must not import internal/%s", name, dep)
				}
			} else if name == "driver" && strings.Contains(strings.Split(imp, "/")[0], ".") {
				t.Errorf("internal/driver must use the standard library only, not %s", imp)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
