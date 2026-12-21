package generic_test

import (
	"testing"

	"github.com/geneowak/local-deploy/internal/driver/drivertest"
	"github.com/geneowak/local-deploy/internal/drivers/generic"
)

func TestDriver(t *testing.T) { drivertest.Run(t, &generic.Driver) }
