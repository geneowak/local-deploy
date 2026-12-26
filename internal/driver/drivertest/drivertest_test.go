package drivertest

import (
	"fmt"
	"io/fs"
	"maps"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/geneowak/local-deploy/internal/driver"
)

// recorder collects failures instead of failing the real test.
type recorder struct {
	testing.TB
	errs []string
}

func (r *recorder) Helper()                   {}
func (r *recorder) Error(args ...any)         { r.errs = append(r.errs, fmt.Sprint(args...)) }
func (r *recorder) Errorf(f string, a ...any) { r.errs = append(r.errs, fmt.Sprintf(f, a...)) }
func (r *recorder) Fatal(args ...any)         { r.Error(args...); runtime.Goexit() }
func (r *recorder) Fatalf(f string, a ...any) { r.Errorf(f, a...); runtime.Goexit() }
func (r *recorder) Failed() bool              { return len(r.errs) > 0 }

// failures runs check and returns what it reported.
func failures(t *testing.T, check func(testing.TB)) string {
	r := &recorder{TB: t}
	done := make(chan struct{})
	go func() { defer close(done); check(r) }()
	<-done
	return strings.Join(r.errs, "\n")
}

var goodTemplates = fstest.MapFS{
	"upstream.conf.tmpl":  {Data: []byte("server 127.0.0.1:{{.ActivePort}};")},
	"site_http.conf.tmpl": {Data: []byte("server_name {{.Domain}} {{.AliasServerNames}};")},
	"site_ssl.conf.tmpl":  {Data: []byte("server_name {{.Domain}} {{.AliasServerNames}}; ssl")},
}

func goodScaffold() fstest.MapFS {
	return fstest.MapFS{
		"Dockerfile":                {Data: []byte("FROM alpine AS build\nUSER 0\nFROM alpine\nARG VITE_TITLE\nUSER 1000:1000\n")},
		".dockerignore":             {Data: []byte(".env\n.env.*\n")},
		"docker-compose.deploy.yml": {Data: []byte("services:\n  app:\n    build: .\n")},
		".env.deploy.example":       {Data: []byte("DEPLOY_APP=test\nDEPLOY_HOST=203.0.113.10\nDEPLOY_USER=deploy\nDEPLOY_DOMAIN=example.com\nVITE_TITLE=Hi\n")},
	}
}

func goodDriver() *driver.Driver {
	return &driver.Driver{
		Name: "test", Description: "test driver",
		Defaults:         driver.Defaults{ContainerPort: 8080, ContainerUID: 1000, ContainerGID: 1000, HealthPath: "/", ClientMaxBodySize: "1m", StopGracePeriod: time.Second},
		BuildArgPrefixes: []string{"VITE_"},
		Paths:            []driver.Path{{Rel: "data/uploads", Kind: driver.Dir, Mode: 0o755}},
		Templates:        goodTemplates,
		Scaffold:         goodScaffold(),
	}
}

func TestRun_GoodDriver(t *testing.T) {
	Run(t, goodDriver())
}

func TestChecks_ReportBrokenDrivers(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(d *driver.Driver)
		check  func(testing.TB, *driver.Driver)
		want   string
	}{
		{"bad name", func(d *driver.Driver) { d.Name = "My Driver" }, checkMetadata, "Name"},
		{"no description", func(d *driver.Driver) { d.Description = " " }, checkMetadata, "Description"},
		{"guarded without reason", func(d *driver.Driver) { d.Rollback.Mode = driver.RollbackGuarded }, checkMetadata, "Reason"},
		{"lower-case prefix", func(d *driver.Driver) { d.BuildArgPrefixes = []string{"vite_"} }, checkMetadata, "upper case"},
		{"DEPLOY_ prefix", func(d *driver.Driver) { d.BuildArgPrefixes = []string{"DEPLOY_"} }, checkMetadata, "reserved"},
		{"DEPLOY_ required env", func(d *driver.Driver) { d.RequiredEnv = []string{"DEPLOY_HOST"} }, checkMetadata, "RequiredEnv"},
		{"root uid", func(d *driver.Driver) { d.Defaults.ContainerUID = 0 }, func(t testing.TB, d *driver.Driver) { checkDefaults(t, d.Defaults) }, "non-root"},
		{"bad port", func(d *driver.Driver) { d.Defaults.ContainerPort = 0 }, func(t testing.TB, d *driver.Driver) { checkDefaults(t, d.Defaults) }, "ContainerPort"},
		{"bad health path", func(d *driver.Driver) { d.Defaults.HealthPath = "up" }, func(t testing.TB, d *driver.Driver) { checkDefaults(t, d.Defaults) }, "HealthPath"},
		{"bad body size", func(d *driver.Driver) { d.Defaults.ClientMaxBodySize = "1 MB" }, func(t testing.TB, d *driver.Driver) { checkDefaults(t, d.Defaults) }, "ClientMaxBodySize"},
		{"path outside data", func(d *driver.Driver) { d.Paths = []driver.Path{{Rel: "shared", Mode: 0o755}} }, func(t testing.TB, d *driver.Driver) { checkPaths(t, d.Paths) }, "inside data/"},
		{"duplicate path", func(d *driver.Driver) { d.Paths = append(d.Paths, d.Paths[0]) }, func(t testing.TB, d *driver.Driver) { checkPaths(t, d.Paths) }, "twice"},
		{"missing template", func(d *driver.Driver) { d.Templates = fstest.MapFS{} }, checkTemplates, "missing template"},
		{"upstream ignores port", func(d *driver.Driver) {
			d.Templates = replace(goodTemplates, "upstream.conf.tmpl", "server 127.0.0.1:80;")
		}, checkTemplates, "127.0.0.1:<port>"},
		{"site drops aliases", func(d *driver.Driver) { d.Templates = replace(goodTemplates, "site_ssl.conf.tmpl", "{{.Domain}}") }, checkTemplates, "alias"},
		{"missing scaffold file", func(d *driver.Driver) { delete(d.Scaffold.(fstest.MapFS), ".env.deploy.example") }, checkScaffold, "missing .env.deploy.example"},
		{"root final stage", func(d *driver.Driver) { setFile(d, "Dockerfile", "FROM alpine\nUSER 1000\nFROM alpine\n") }, checkScaffold, "no USER"},
		{"user mismatch", func(d *driver.Driver) { setFile(d, "Dockerfile", "FROM alpine\nARG VITE_TITLE\nUSER app\n") }, checkScaffold, "ContainerUID"},
		{"gid mismatch", func(d *driver.Driver) { setFile(d, "Dockerfile", "FROM alpine\nARG VITE_TITLE\nUSER 1000:5\n") }, checkScaffold, "ContainerGID"},
		{"entrypoint ignores commands", func(d *driver.Driver) {
			setFile(d, "Dockerfile", "FROM alpine\nARG VITE_TITLE\nUSER 1000:1000\nENTRYPOINT [\"/app\"]\n")
		}, checkScaffold, "DEPLOY_RELEASE_CMD"},
		{"missing ARG", func(d *driver.Driver) { setFile(d, "Dockerfile", "FROM alpine\nUSER 1000\n") }, checkScaffold, "VITE_TITLE"},
		{"env files in build context", func(d *driver.Driver) { setFile(d, ".dockerignore", "node_modules\n.env.deploy.example\n") }, checkScaffold, ".env.deploy.production"},
		{"wrong DEPLOY_APP", func(d *driver.Driver) { d.Name = "other" }, checkScaffold, "DEPLOY_APP"},
		{"credential in example", func(d *driver.Driver) { appendFile(d, ".env.deploy.example", "DEPLOY_SUDO_PASSWORD=x\n") }, checkScaffold, "credential"},
		{"invalid example", func(d *driver.Driver) { appendFile(d, ".env.deploy.example", "DEPLOY_TYPO=1\n") }, checkScaffold, "DEPLOY_TYPO"},
		{"public port", func(d *driver.Driver) {
			setFile(d, "docker-compose.deploy.yml", "services:\n  app:\n    build: .\n  db:\n    image: postgres\n    ports: [\"5432:5432\"]\n")
		}, checkScaffold, "docker-compose.deploy.yml"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := goodDriver()
			c.mutate(d)
			got := failures(t, func(tb testing.TB) { c.check(tb, d) })
			if !strings.Contains(got, c.want) {
				t.Fatalf("reported %q, want it to mention %q", got, c.want)
			}
		})
	}
}

func replace(m fstest.MapFS, name, content string) fstest.MapFS {
	out := fstest.MapFS{}
	maps.Copy(out, m)
	out[name] = &fstest.MapFile{Data: []byte(content)}
	return out
}

func setFile(d *driver.Driver, name, content string) {
	d.Scaffold.(fstest.MapFS)[name] = &fstest.MapFile{Data: []byte(content)}
}

func appendFile(d *driver.Driver, name, extra string) {
	data, _ := fs.ReadFile(d.Scaffold, name)
	setFile(d, name, string(data)+extra)
}
