package compose_test

import (
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/compose"
	"github.com/geneowak/local-deploy/internal/drivers"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

// TestTransform_Golden pins the server-side compose file generated for every driver's
// scaffold and for testdata/*.in.yml. Review the diff after `go test -update`.
func TestTransform_Golden(t *testing.T) {
	inputs := map[string][]byte{}
	for _, d := range drivers.Builtin {
		data, err := fs.ReadFile(d.Scaffold, "docker-compose.deploy.yml")
		if err != nil {
			t.Fatal(err)
		}
		inputs["scaffold-"+d.Name] = data
	}
	files, _ := filepath.Glob(filepath.Join("testdata", "*.in.yml"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		inputs[filepath.Base(f[:len(f)-len(".in.yml")])] = data
	}

	for name, input := range inputs {
		t.Run(name, func(t *testing.T) {
			res, err := compose.Transform(t.Context(), input, compose.TransformOptions{
				ProjectName:     "example_com",
				BluePort:        8080,
				GreenPort:       8081,
				ContainerPort:   8080,
				StopGracePeriod: 30 * time.Second,
				AppEnv:          map[string]string{"DB_PASSWORD": "from-env-file"},
			})
			if err != nil {
				t.Fatal(err)
			}
			golden := filepath.Join("testdata", name+".golden.yml")
			if *update {
				if err := os.WriteFile(golden, res.YAML, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatalf("%v (run go test -update to create it)", err)
			}
			if string(res.YAML) != string(want) {
				t.Errorf("Transform output differs from %s (run go test -update and review the diff):\n%s", golden, res.YAML)
			}
		})
	}
}
