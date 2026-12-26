package compose_test

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/types"
	"gopkg.in/yaml.v3"

	"github.com/geneowak/local-deploy/internal/compose"
)

func loadGeneratedProjectWithProfiles(t *testing.T, yamlBytes []byte, profiles []string) *types.Project {
	t.Helper()
	serverDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(serverDir, "shared"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "shared", ".env"), []byte("APP_KEY=base64:test=\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	details := types.ConfigDetails{
		WorkingDir: serverDir,
		ConfigFiles: []types.ConfigFile{
			{
				Filename: filepath.Join(serverDir, "docker-compose.yml"),
				Content:  yamlBytes,
			},
		},
		Environment: types.Mapping{
			"APP_IMAGE":   "find-mass-com-app:20261113-150000",
			"DB_PASSWORD": "runtime-db-password",
		},
	}
	proj, err := loader.LoadWithContext(t.Context(), details, loader.WithProfiles(profiles), func(o *loader.Options) {
		o.SkipConsistencyCheck = true
	})
	if err != nil {
		t.Fatalf("compose-go failed loading generated YAML (profiles=%v): %v\nYAML:\n%s", profiles, err, string(yamlBytes))
	}
	return proj
}

func serviceNamesOf(proj *types.Project) []string {
	var names []string
	for name := range proj.Services {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestTransform_SingleContainerApp(t *testing.T) {
	input := []byte(`
version: "3.9"
services:
  app:
    build: .
    container_name: hardcoded-name
`)
	res, err := compose.Transform(t.Context(), input, compose.TransformOptions{
		ProjectName:     "spa_example_com",
		BluePort:        8080,
		GreenPort:       8081,
		ContainerPort:   8080,
		StopGracePeriod: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("Transform failed: %v", err)
	}

	out := string(res.YAML)
	if strings.Contains(out, "version:") || strings.Contains(out, "hardcoded-name") || strings.Contains(out, "build:") {
		t.Fatalf("deprecated version, container_name, or build leaked into generated YAML:\n%s", out)
	}

	// Default profile has zero active services when there are no backing services.
	defaultProj := loadGeneratedProjectWithProfiles(t, res.YAML, nil)
	if len(defaultProj.Services) != 0 {
		t.Fatalf("default profile services = %v, want empty", serviceNamesOf(defaultProj))
	}

	blueProj := loadGeneratedProjectWithProfiles(t, res.YAML, []string{"blue"})
	if !slices.Equal(serviceNamesOf(blueProj), []string{"app-blue"}) {
		t.Fatalf("blue profile services = %v, want [app-blue]", serviceNamesOf(blueProj))
	}
	bluePort := blueProj.Services["app-blue"].Ports[0]
	if bluePort.HostIP != "127.0.0.1" || bluePort.Published != "8080" || bluePort.Target != 8080 {
		t.Fatalf("unexpected app-blue port config: %+v", bluePort)
	}

	greenProj := loadGeneratedProjectWithProfiles(t, res.YAML, []string{"green"})
	if !slices.Equal(serviceNamesOf(greenProj), []string{"app-green"}) {
		t.Fatalf("green profile services = %v, want [app-green]", serviceNamesOf(greenProj))
	}
}

func TestTransform_BackingServicesAndSidecars(t *testing.T) {
	input := []byte(`
services:
  app:
    build:
      context: .
      dockerfile: Dockerfile
    volumes:
      - ./data/storage:/var/www/html/storage
      - ./data/database.sqlite:/var/www/html/database/database.sqlite
    depends_on:
      - postgres
      - redis

  postgres:
    image: postgres:16-alpine
    environment:
      POSTGRES_PASSWORD: ${DB_PASSWORD}
    ports:
      - "127.0.0.1:15432:5432"
    volumes:
      - postgres_data:/var/lib/postgresql/data

  redis:
    image: redis:7-alpine
    volumes:
      - redis_data:/data

  queue:
    image: ${APP_IMAGE}
    command: ["php", "artisan", "queue:work"]
    volumes:
      - ./data/storage:/var/www/html/storage
    depends_on:
      - app
      - redis

  horizon:
    image: $APP_IMAGE
    command: ["php", "artisan", "horizon"]
    depends_on:
      app:
        condition: service_started
      redis:
        condition: service_started

volumes:
  postgres_data:
  redis_data:
`)

	res, err := compose.Transform(t.Context(), input, compose.TransformOptions{
		ProjectName:     "find-mass-com",
		BluePort:        8082,
		GreenPort:       8083,
		ContainerPort:   8080,
		StopGracePeriod: 65 * time.Second,
		AppEnv:          map[string]string{"DB_PASSWORD": "super-secret-value"},
	})
	if err != nil {
		t.Fatalf("Transform failed: %v", err)
	}

	if !slices.Equal(res.BackingServices, []string{"postgres", "redis"}) {
		t.Fatalf("BackingServices = %v", res.BackingServices)
	}
	if !slices.Equal(res.SidecarServices, []string{"horizon", "queue"}) {
		t.Fatalf("SidecarServices = %v", res.SidecarServices)
	}
	wantBinds := []string{"./data/database.sqlite", "./data/storage"}
	if !slices.Equal(res.BindMountPaths, wantBinds) {
		t.Fatalf("BindMountPaths = %v, want %v", res.BindMountPaths, wantBinds)
	}

	outStr := string(res.YAML)
	// Critical security & portability invariants:
	// 1. Secrets must NOT be interpolated into plaintext in docker-compose.yml.
	if strings.Contains(outStr, "super-secret-value") {
		t.Fatalf("secret value leaked into generated docker-compose.yml:\n%s", outStr)
	}
	// 2. ${DB_PASSWORD}, ${APP_IMAGE}, and ./data/storage relative paths must remain intact.
	for _, token := range []string{"${DB_PASSWORD}", "${APP_IMAGE}", "./data/storage:/var/www/html/storage", "./shared/.env", "1m5s"} {
		if !strings.Contains(outStr, token) {
			t.Fatalf("expected %q in generated YAML:\n%s", token, outStr)
		}
	}

	// Verify profile isolation through official compose-go loader:
	defaultProj := loadGeneratedProjectWithProfiles(t, res.YAML, nil)
	if !slices.Equal(serviceNamesOf(defaultProj), []string{"postgres", "redis"}) {
		t.Fatalf("default profile = %v, want [postgres redis]", serviceNamesOf(defaultProj))
	}

	blueProj := loadGeneratedProjectWithProfiles(t, res.YAML, []string{"blue"})
	if !slices.Equal(serviceNamesOf(blueProj), []string{"app-blue", "postgres", "redis"}) {
		t.Fatalf("blue profile = %v, want [app-blue postgres redis]", serviceNamesOf(blueProj))
	}

	sidecarsProj := loadGeneratedProjectWithProfiles(t, res.YAML, []string{"sidecars"})
	if !slices.Equal(serviceNamesOf(sidecarsProj), []string{"horizon", "postgres", "queue", "redis"}) {
		t.Fatalf("sidecars profile = %v, want [horizon postgres queue redis]", serviceNamesOf(sidecarsProj))
	}

	// Deterministic output check: transforming the same input twice yields identical bytes.
	res2, err := compose.Transform(t.Context(), input, compose.TransformOptions{
		ProjectName:     "find-mass-com",
		BluePort:        8082,
		GreenPort:       8083,
		ContainerPort:   8080,
		StopGracePeriod: 65 * time.Second,
		AppEnv:          map[string]string{"DB_PASSWORD": "super-secret-value"},
	})
	if err != nil || string(res2.YAML) != outStr {
		t.Fatal("Transform YAML output is not deterministic")
	}
}

func TestValidateBytes_PortSafetyAndErrorCases(t *testing.T) {
	cases := []struct {
		name             string
		yaml             string
		allowPublicPorts bool
		wantErrSub       string
	}{
		{
			name: "blocks 0.0.0.0 implicit short port on postgres",
			yaml: `
services:
  app:
    build: .
  postgres:
    image: postgres:16-alpine
    ports:
      - "5432:5432"
`,
			wantErrSub: "unsafe public port binding on service \"postgres\"",
		},
		{
			name: "blocks ephemeral single-port publish on redis",
			yaml: `
services:
  app:
    build: .
  redis:
    image: redis:7-alpine
    ports:
      - "6379"
`,
			wantErrSub: "unsafe public port binding on service \"redis\"",
		},
		{
			name: "blocks explicit 0.0.0.0 long syntax port",
			yaml: `
services:
  app:
    build: .
  redis:
    image: redis:7-alpine
    ports:
      - target: 6379
        published: "6379"
        host_ip: 0.0.0.0
`,
			wantErrSub: "unsafe public port binding on service \"redis\"",
		},
		{
			name: "allows IPv6 loopback ports",
			yaml: `
services:
  app:
    build: .
  redis:
    image: redis:7-alpine
    ports:
      - "[::1]:6379:6379"
      - target: 6380
        published: "6380"
        host_ip: "::1"
      - "127.0.0.1:6381:6381"
`,
		},
		{
			name: "blocks IPv6 any-address port",
			yaml: `
services:
  app:
    build: .
  redis:
    image: redis:7-alpine
    ports:
      - "[::]:6379:6379"
`,
			wantErrSub: "unsafe public port binding on service \"redis\"",
		},
		{
			name: "rejects container_name on a backing service",
			yaml: `
services:
  app:
    build: .
  redis:
    image: redis:7-alpine
    container_name: redis
`,
			wantErrSub: `service "redis" sets container_name "redis"`,
		},
		{
			name: "allows public port when AllowPublicPorts is true",
			yaml: `
services:
  app:
    build: .
  redis:
    image: redis:7-alpine
    ports:
      - "6379:6379"
`,
			allowPublicPorts: true,
			wantErrSub:       "",
		},
		{
			name: "rejects missing app service",
			yaml: `
services:
  redis:
    image: redis:7-alpine
`,
			wantErrSub: "must define an `app` service",
		},
		{
			name: "rejects reserved app-blue service",
			yaml: `
services:
  app:
    build: .
  app-blue:
    image: nginx:alpine
`,
			wantErrSub: "\"app-blue\" is reserved",
		},
		{
			name: "rejects build on non-app service",
			yaml: `
services:
  app:
    build: .
  worker:
    build: ./worker
`,
			wantErrSub: "non-app service \"worker\" cannot use `build:`",
		},
		{
			name: "rejects non-app service without image",
			yaml: `
services:
  app:
    build: .
  worker:
    command: ["echo", "hi"]
`,
			wantErrSub: "non-app service \"worker\" must specify `image:`",
		},
		{
			name: "allows missing local env_file during pre-flight validation",
			yaml: `
services:
  app:
    build: .
    env_file:
      - .env.nonexistent.local
`,
			wantErrSub: "",
		},
		{
			name: "rejects parent directory traversal in bind mount",
			yaml: `
services:
  app:
    build: .
    volumes:
      - ../outside:/data
`,
			wantErrSub: "escapes the deployment directory",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compose.ValidateBytes(t.Context(), []byte(tc.yaml), compose.ValidationOptions{
				AllowPublicPorts: tc.allowPublicPorts,
			})
			if tc.wantErrSub == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
				t.Fatalf("got err = %v, want substring %q", err, tc.wantErrSub)
			}
		})
	}
}

// Every driver's scaffold compose file is validated by drivertest; this covers file I/O.
func TestValidateFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "docker-compose.deploy.yml")
	if err := os.WriteFile(path, []byte("services:\n  app:\n    build: .\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := compose.ValidateFile(t.Context(), path, compose.ValidationOptions{ProjectName: "example"}); err != nil {
		t.Fatalf("ValidateFile: %v", err)
	}
	if _, err := compose.ValidateFile(t.Context(), path+".missing", compose.ValidationOptions{}); err == nil {
		t.Fatal("ValidateFile on a missing file succeeded")
	}
}

func TestTransform_KeepsEnvFilesAndStopGracePeriods(t *testing.T) {
	const file = `
services:
  app:
    build: .
    env_file:
      - path: ./shared/extra.env
        required: false
  queue:
    image: ${APP_IMAGE}
  reports:
    image: ${APP_IMAGE}
    stop_grace_period: 5m
  db:
    image: postgres:16-alpine
`
	res, err := compose.Transform(t.Context(), []byte(file), compose.TransformOptions{
		ProjectName: "example_com", BluePort: 8080, GreenPort: 8081, ContainerPort: 8080, StopGracePeriod: 65 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Services map[string]struct {
			EnvFile         []any  `yaml:"env_file"`
			StopGracePeriod string `yaml:"stop_grace_period"`
		}
	}
	if err := yaml.Unmarshal(res.YAML, &doc); err != nil {
		t.Fatal(err)
	}
	// A worker needs as long as the app to finish what it is doing; a database keeps its own.
	for name, want := range map[string]string{"app-blue": "1m5s", "queue": "1m5s", "reports": "5m", "db": ""} {
		if got := doc.Services[name].StopGracePeriod; got != want {
			t.Errorf("%s: stop_grace_period %q, want %q", name, got, want)
		}
	}
	if got := fmt.Sprint(doc.Services["app-blue"].EnvFile); got != "[./shared/.env map[path:./shared/extra.env required:false]]" {
		t.Errorf("app-blue: env_file %s", got)
	}
}

// Only the image and the compose file reach the server, so other project files are missing there.
func TestValidate_WarnsAboutFilesThatStayBehind(t *testing.T) {
	const file = `
services:
  app:
    build: .
    env_file: .env
    volumes:
      - ./data/uploads:/app/uploads
      - /srv/shared:/shared
  redis:
    image: redis:7-alpine
    volumes:
      - ./docker/redis.conf:/etc/redis.conf
      - redis_data:/data
volumes:
  redis_data:
`
	insp, err := compose.ValidateBytes(t.Context(), []byte(file), compose.ValidationOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(insp.Warnings) != 2 || !strings.Contains(insp.Warnings[0], `"app" loads env_file .env,`) || !strings.Contains(insp.Warnings[1], `"redis" mounts ./docker/redis.conf,`) {
		t.Fatalf("warnings %q", insp.Warnings)
	}
}
