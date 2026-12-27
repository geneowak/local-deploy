package hugo_test

import (
	"io/fs"
	"testing"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/driver/drivertest"
	"github.com/geneowak/local-deploy/internal/drivers/hugo"
)

func TestDriver(t *testing.T) { drivertest.Run(t, &hugo.Driver) }

// Hugo writes the base URL into feeds, the sitemap and canonical links, so the example env
// file must derive it from the domain being deployed, not leave the one in hugo.toml.
func TestScaffold_BaseURLFollowsDomain(t *testing.T) {
	example, err := fs.ReadFile(hugo.Driver.Scaffold, ".env.deploy.example")
	if err != nil {
		t.Fatal(err)
	}
	dockerfile, err := fs.ReadFile(hugo.Driver.Scaffold, "Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	values, err := config.ParseEnvBytes(example)
	if err != nil {
		t.Fatal(err)
	}
	_, env := config.SplitDeployAndAppEnv(values)
	args, _, err := hugo.Driver.BuildArgs(t.Context(), t.TempDir(), env, nil, string(dockerfile))
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://" + values["DEPLOY_DOMAIN"] + "/"; args["HUGO_BASEURL"] != want {
		t.Errorf("HUGO_BASEURL = %q, want %q", args["HUGO_BASEURL"], want)
	}
}

func TestBuildArgs_OnlyHugoKeys(t *testing.T) {
	env := map[string]string{"HUGO_VERSION": "0.173.2", "HUGO_PARAMS_ANALYTICS": "x", "SECRET": "runtime"}
	dockerfile := "ARG HUGO_VERSION\nFROM hugo:${HUGO_VERSION}\nARG HUGO_PARAMS_ANALYTICS\n"
	args, _, err := hugo.Driver.BuildArgs(t.Context(), t.TempDir(), env, nil, dockerfile)
	if err != nil || len(args) != 2 || args["SECRET"] != "" {
		t.Fatalf("BuildArgs = %v, %v", args, err)
	}
}
