// Package drivers lists the app drivers compiled into local-deploy.
//
// Adding a driver takes one directory under internal/drivers and one entry in Builtin;
// see docs/writing-a-driver.md.
package drivers

import (
	"slices"

	"github.com/geneowak/local-deploy/internal/driver"
	"github.com/geneowak/local-deploy/internal/drivers/generic"
	"github.com/geneowak/local-deploy/internal/drivers/golang"
	"github.com/geneowak/local-deploy/internal/drivers/hugo"
	"github.com/geneowak/local-deploy/internal/drivers/laravel"
	"github.com/geneowak/local-deploy/internal/drivers/spa"
)

// Builtin is every compiled-in driver, sorted by name.
var Builtin = []*driver.Driver{&generic.Driver, &golang.Driver, &hugo.Driver, &laravel.Driver, &spa.Driver}

// Lookup returns the driver named name.
func Lookup(name string) (*driver.Driver, bool) {
	i := slices.IndexFunc(Builtin, func(d *driver.Driver) bool { return d.Name == name })
	if i < 0 {
		return nil, false
	}
	return Builtin[i], true
}

// Names returns the names of all drivers, sorted.
func Names() []string {
	names := make([]string, len(Builtin))
	for i, d := range Builtin {
		names[i] = d.Name
	}
	return names
}
