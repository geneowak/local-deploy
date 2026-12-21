package spa_test

import (
	"testing"

	"github.com/geneowak/local-deploy/internal/driver/drivertest"
	"github.com/geneowak/local-deploy/internal/drivers/spa"
)

func TestDriver(t *testing.T) { drivertest.Run(t, &spa.Driver) }

func TestBuildArgs_FrontendPrefixes(t *testing.T) {
	env := map[string]string{"VITE_A": "1", "REACT_APP_B": "2", "NEXT_PUBLIC_C": "3", "NUXT_PUBLIC_D": "4", "PUBLIC_E": "5", "SECRET": "runtime"}
	dockerfile := "FROM node\nARG VITE_A\nARG REACT_APP_B\nARG NEXT_PUBLIC_C\nARG NUXT_PUBLIC_D\nARG PUBLIC_E\n"
	args, _, err := spa.Driver.BuildArgs(t.Context(), t.TempDir(), env, nil, dockerfile)
	if err != nil || len(args) != 5 || args["SECRET"] != "" {
		t.Fatalf("BuildArgs = %v, %v", args, err)
	}
}
