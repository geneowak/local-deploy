package examples_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/examples"
	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/drivers"
	_ "github.com/geneowak/local-deploy/internal/drivers/go"
	_ "github.com/geneowak/local-deploy/internal/drivers/laravel"
	_ "github.com/geneowak/local-deploy/internal/drivers/spa"
)

func TestEmbeddedExamplesMatchDriverValidationAndBuildArgs(t *testing.T) {
	expectedUsers := map[string]string{
		"laravel": "USER 1337:1000",
		"spa":     "USER 101:101",
		"go":      "USER 65532:65532",
	}

	for _, drv := range drivers.All() {
		t.Run(drv.Name(), func(t *testing.T) {
			exFS := examples.SubFS(drv.Name())

			dockerfileBytes, err := fs.ReadFile(exFS, "Dockerfile")
			if err != nil {
				t.Fatalf("missing Dockerfile: %v", err)
			}
			dockerfile := string(dockerfileBytes)
			if !strings.Contains(dockerfile, "EXPOSE 8080") {
				t.Fatalf("%s Dockerfile must EXPOSE 8080", drv.Name())
			}
			if wantUser := expectedUsers[drv.Name()]; !strings.Contains(dockerfile, wantUser) {
				t.Fatalf("%s Dockerfile missing %q", drv.Name(), wantUser)
			}

			if _, err := fs.ReadFile(exFS, "docker-compose.deploy.yml"); err != nil {
				t.Fatalf("missing docker-compose.deploy.yml: %v", err)
			}

			envBytes, err := fs.ReadFile(exFS, ".env.deploy.example")
			if err != nil {
				t.Fatalf("missing .env.deploy.example: %v", err)
			}
			rawEnv, err := config.ParseEnvBytes(envBytes)
			if err != nil {
				t.Fatalf("parse .env.deploy.example failed: %v", err)
			}
			cfg, appEnv, err := config.Parse(rawEnv, config.Options{Defaults: drv.Defaults(), LookupEnv: func(string) (string, bool) { return "", false }})
			if err != nil {
				t.Fatalf("config.Parse on .env.deploy.example failed: %v", err)
			}
			if _, err := drv.ValidateConfig(cfg, appEnv, ""); err != nil {
				t.Fatalf("ValidateConfig on .env.deploy.example failed: %v", err)
			}
			if _, _, err := drv.ExtractBuildArgs(appEnv, cfg.BuildArgs, dockerfile); err != nil {
				t.Fatalf("ExtractBuildArgs parity check failed between .env.deploy.example and Dockerfile: %v", err)
			}
		})
	}
}
