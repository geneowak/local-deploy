package godriver

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"os/exec"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/examples"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
)

//go:embed nginx/*.tmpl
var nginxTemplatesFS embed.FS

func init() {
	drivers.Register(New())
}

// Driver implements drivers.AppDriver for Go HTTP services and APIs.
type Driver struct {
	GitCommitResolver func() string
	NowUTC            func() time.Time
}

func New() *Driver {
	return &Driver{
		GitCommitResolver: defaultGitShortSHA,
		NowUTC:            func() time.Time { return time.Now().UTC() },
	}
}

func (d *Driver) Name() string {
	return "go"
}

func (d *Driver) Description() string {
	return "Deploy a Go web service or API (static Alpine build -> non-root runtime)"
}

func (d *Driver) Defaults() config.DriverDefaults {
	return config.DriverDefaults{
		ContainerPort:     8080,
		ContainerUID:      65532,
		ContainerGID:      65532,
		HealthPath:        "/health",
		ClientMaxBodySize: "20m",
		StopGracePeriod:   15 * time.Second,
		DisableRollback:   true,
	}
}

func (d *Driver) RollbackPolicy() (drivers.RollbackMode, string) {
	return drivers.RollbackGuarded, "Go applications frequently run database migrations on startup"
}

func (d *Driver) ProxyTemplates(webserver string) (fs.FS, error) {
	if webserver != "nginx" {
		return nil, fmt.Errorf("go driver does not bundle templates for webserver %q", webserver)
	}
	return fs.Sub(nginxTemplatesFS, "nginx")
}

// ExtractBuildArgs collects BUILD_* variables (requiring matching Dockerfile ARGs) plus automatic
// VERSION, COMMIT_SHA, and BUILD_TIME metadata whenever those ARGs are declared in the Dockerfile.
func (d *Driver) ExtractBuildArgs(
	appEnv map[string]string,
	extraBuildArgs []string,
	dockerfileContent string,
) (map[string]string, []string, error) {
	args, err := drivers.CollectPrefixedBuildArgs(appEnv, []string{"BUILD_"}, extraBuildArgs, dockerfileContent)
	if err != nil {
		return nil, nil, err
	}

	declaredARGs := drivers.ParseDockerfileARGs(dockerfileContent)

	if declaredARGs["VERSION"] {
		if v, ok := appEnv["VERSION"]; ok && strings.TrimSpace(v) != "" {
			args["VERSION"] = v
		} else {
			args["VERSION"] = "dev"
		}
	}
	if declaredARGs["COMMIT_SHA"] {
		if v, ok := appEnv["COMMIT_SHA"]; ok && strings.TrimSpace(v) != "" {
			args["COMMIT_SHA"] = v
		} else if d.GitCommitResolver != nil {
			args["COMMIT_SHA"] = d.GitCommitResolver()
		} else {
			args["COMMIT_SHA"] = "unknown"
		}
	}
	if declaredARGs["BUILD_TIME"] {
		if v, ok := appEnv["BUILD_TIME"]; ok && strings.TrimSpace(v) != "" {
			args["BUILD_TIME"] = v
		} else if d.NowUTC != nil {
			args["BUILD_TIME"] = d.NowUTC().Format(time.RFC3339)
		}
	}

	return args, nil, nil
}

func (d *Driver) ValidateConfig(_ *config.Config, _ map[string]string, _ string) ([]string, error) {
	return nil, nil
}

func (d *Driver) OnEnvMerge(_, _ map[string]string) (map[string]string, []string) {
	return nil, nil
}

func (d *Driver) PrepareServer(
	_ context.Context,
	_ drivers.RemoteRunner,
	_ *config.Config,
	_ map[string]string,
	_ []string,
) error {
	return nil
}

func (d *Driver) ExampleFS() fs.FS {
	return examples.SubFS("go")
}

func defaultGitShortSHA() string {
	out, err := exec.Command("git", "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return "unknown"
	}
	sha := strings.TrimSpace(string(out))
	if sha == "" {
		return "unknown"
	}
	return sha
}
