// Package generic is the driver for any Dockerized HTTP application. It has conservative
// defaults and no framework hooks; tune it with DEPLOY_* settings and .deploy/nginx/ overrides.
// It is also the starting point for new drivers (see docs/writing-a-driver.md).
package generic

import (
	"embed"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

//go:embed nginx/*.tmpl
var templates embed.FS

//go:embed all:scaffold
var scaffold embed.FS

// Driver deploys any Dockerized HTTP application.
var Driver = driver.Driver{
	Name:        "generic",
	Description: "Any Dockerized HTTP app (bring your own Dockerfile)",
	Defaults: driver.Defaults{
		ContainerPort:     8080,
		ContainerUID:      10001,
		ContainerGID:      10001,
		HealthPath:        "/",
		ClientMaxBodySize: "10m",
		StopGracePeriod:   10 * time.Second,
	},
	Rollback: driver.RollbackPolicy{
		Mode:   driver.RollbackGuarded,
		Reason: "local-deploy cannot tell whether this app migrates its database on start",
	},
	Templates: driver.MustSub(templates, "nginx"),
	Scaffold:  driver.MustSub(scaffold, "scaffold"),
}
