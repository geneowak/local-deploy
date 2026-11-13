package spa

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/geneowak/local-deploy/examples"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
)

//go:embed nginx/*.tmpl
var nginxTemplatesFS embed.FS

var spaBuildPrefixes = []string{
	"VITE_",
	"PUBLIC_",
	"REACT_APP_",
	"NEXT_PUBLIC_",
	"NUXT_PUBLIC_",
}

func init() {
	drivers.Register(New())
}

// Driver implements drivers.AppDriver for static Single-Page Applications (Vite, React, Vue, Svelte, etc.).
type Driver struct{}

func New() *Driver {
	return &Driver{}
}

func (d *Driver) Name() string {
	return "spa"
}

func (d *Driver) Description() string {
	return "Deploy a static Single-Page Application (Node build -> unprivileged Nginx)"
}

func (d *Driver) Defaults() config.DriverDefaults {
	return config.DriverDefaults{
		ContainerPort:     8080,
		ContainerUID:      101,
		ContainerGID:      101,
		HealthPath:        "/",
		ClientMaxBodySize: "5m",
		StopGracePeriod:   10 * time.Second,
		DisableRollback:   false,
	}
}

func (d *Driver) RollbackPolicy() (drivers.RollbackMode, string) {
	return drivers.RollbackAllowed, ""
}

func (d *Driver) ProxyTemplates(webserver string) (fs.FS, error) {
	if webserver != "nginx" {
		return nil, fmt.Errorf("spa driver does not bundle templates for webserver %q", webserver)
	}
	return fs.Sub(nginxTemplatesFS, "nginx")
}

func (d *Driver) ExtractBuildArgs(
	appEnv map[string]string,
	extraBuildArgs []string,
	dockerfileContent string,
) (map[string]string, []string, error) {
	args, err := drivers.CollectPrefixedBuildArgs(appEnv, spaBuildPrefixes, extraBuildArgs, dockerfileContent)
	if err != nil {
		return nil, nil, err
	}

	var warnings []string
	for k := range args {
		upper := strings.ToUpper(k)
		if strings.Contains(upper, "SECRET") || strings.Contains(upper, "PRIVATE") {
			warnings = append(warnings, fmt.Sprintf("%s is statically bundled into browser assets; verify it is not a server secret", k))
		}
	}
	sort.Strings(warnings)
	return args, warnings, nil
}

func (d *Driver) ValidateConfig(_ *config.Config, _ map[string]string, _ string) ([]string, error) {
	// Pure SPAs commonly have zero runtime env vars because config is baked at build time.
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
	return examples.SubFS("spa")
}
