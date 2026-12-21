// Package spa is the driver for static single-page applications (Vite, React, Vue,
// Svelte and similar), built with Node and served by an unprivileged nginx container.
package spa

import (
	"embed"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

//go:embed nginx/*.tmpl
var templates embed.FS

//go:embed all:scaffold
var scaffold embed.FS

// Driver deploys static single-page applications.
var Driver = driver.Driver{
	Name:        "spa",
	Description: "Static single-page app (Node build, served by unprivileged nginx)",
	Defaults: driver.Defaults{
		ContainerPort:     8080,
		ContainerUID:      101,
		ContainerGID:      101,
		HealthPath:        "/",
		ClientMaxBodySize: "5m",
		StopGracePeriod:   10 * time.Second,
	},
	Rollback: driver.RollbackPolicy{Mode: driver.RollbackAllowed},
	// Frontend build-time variables of the common toolchains. They end up in public assets.
	BuildArgPrefixes: []string{"VITE_", "PUBLIC_", "REACT_APP_", "NEXT_PUBLIC_", "NUXT_PUBLIC_"},
	Templates:        driver.MustSub(templates, "nginx"),
	Scaffold:         driver.MustSub(scaffold, "scaffold"),
}
