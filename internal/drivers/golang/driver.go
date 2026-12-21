// Package golang is the driver for Go web services and APIs (static build, non-root runtime).
// Its DEPLOY_APP name is "go".
package golang

import (
	"context"
	"embed"
	"os/exec"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

//go:embed nginx/*.tmpl
var templates embed.FS

//go:embed all:scaffold
var scaffold embed.FS

// Driver deploys Go services.
var Driver = driver.Driver{
	Name:        "go",
	Description: "Go web service or API (static build, non-root runtime)",
	Defaults: driver.Defaults{
		ContainerPort:     8080,
		ContainerUID:      65532,
		ContainerGID:      65532,
		HealthPath:        "/health",
		ClientMaxBodySize: "20m",
		StopGracePeriod:   15 * time.Second,
	},
	Rollback: driver.RollbackPolicy{
		Mode:   driver.RollbackGuarded,
		Reason: "Go services often run database migrations on start",
	},
	BuildArgPrefixes: []string{"BUILD_"},
	Templates:        driver.MustSub(templates, "nginx"),
	Scaffold:         driver.MustSub(scaffold, "scaffold"),
	Hooks:            driver.Hooks{ExtraBuildArgs: versionArgs},
}

// versionArgs fills the VERSION and COMMIT_SHA ARGs when the Dockerfile declares them:
// from the env file if set, else "dev" and the project's short git commit.
func versionArgs(ctx context.Context, in driver.BuildInput) (map[string]string, error) {
	args := map[string]string{}
	if in.DeclaredArgs["VERSION"] {
		args["VERSION"] = in.Env["VERSION"]
		if strings.TrimSpace(args["VERSION"]) == "" {
			args["VERSION"] = "dev"
		}
	}
	if in.DeclaredArgs["COMMIT_SHA"] {
		args["COMMIT_SHA"] = in.Env["COMMIT_SHA"]
		if strings.TrimSpace(args["COMMIT_SHA"]) == "" {
			args["COMMIT_SHA"] = gitCommit(ctx, in.ProjectDir)
		}
	}
	return args, nil
}

func gitCommit(ctx context.Context, dir string) string {
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--short", "HEAD")
	cmd.Dir = dir
	out, err := cmd.Output()
	if sha := strings.TrimSpace(string(out)); err == nil && sha != "" {
		return sha
	}
	return "unknown"
}
