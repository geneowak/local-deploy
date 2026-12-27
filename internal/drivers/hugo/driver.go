// Package hugo is the driver for Hugo sites and blogs, built with the official Hugo image
// and served by an unprivileged nginx container.
package hugo

import (
	"embed"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

//go:embed nginx/*.tmpl
var templates embed.FS

//go:embed all:scaffold
var scaffold embed.FS

// Driver deploys Hugo sites.
var Driver = driver.Driver{
	Name:        "hugo",
	Description: "Hugo site or blog (static build, served by unprivileged nginx)",
	Defaults: driver.Defaults{
		ContainerPort:     8080,
		ContainerUID:      101,
		ContainerGID:      101,
		HealthPath:        "/",
		ClientMaxBodySize: "1m",
		StopGracePeriod:   10 * time.Second,
	},
	Rollback: driver.RollbackPolicy{Mode: driver.RollbackAllowed},
	// Hugo reads its configuration from HUGO_* variables too, e.g. HUGO_BASEURL and
	// HUGO_PARAMS_*. HUGO_VERSION picks the build image. All of them can end up in the pages.
	BuildArgPrefixes: []string{"HUGO_"},
	Templates:        driver.MustSub(templates, "nginx"),
	Scaffold:         driver.MustSub(scaffold, "scaffold"),
}
