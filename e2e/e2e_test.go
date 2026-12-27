//go:build e2e

// Package e2e runs the local-deploy binary against a real host: init, deploys under load, a
// failed release command, deploys cut off midway, rollback, deploys from CI with a
// restricted key, certificates from a test CA, a second site, a restart of the host's
// services, destroy, cleanup and both privilege modes, checking what nginx serves after
// each step.
//
// By default the host is a container booting systemd (see testdata/host), which needs a
// Docker that can run privileged containers (Docker Desktop, OrbStack, Colima or Linux):
//
//	go test -tags=e2e -timeout 40m -v ./e2e
//
// E2E_BASE picks the container's image (default ubuntu:24.04; also ubuntu:22.04 and
// debian:12). To use an existing host instead, such as a CI runner or a throwaway VPS,
// set E2E_HOST, E2E_PORT, E2E_USER, E2E_KEY_FILE, E2E_KNOWN_HOSTS_FILE and
// E2E_SUDO_PASSWORD. The host must allow that user to run Docker containers and
// nginx; init installs what is missing. UFW is only enabled in containers.
package e2e_test

import (
	"bufio"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/geneowak/local-deploy/internal/remote"
)

const (
	domain       = "app.e2e.test"
	site         = "app_e2e_test"
	secondDomain = "two.e2e.test"
	deployPath   = "/opt/deployments"
	sudoPassword = "e2e-sudo-password" // set in testdata/host/Dockerfile
)

// target is the host under test.
type target struct {
	host, user, keyFile, knownHostsFile, sudoPassword string
	port                                              int
	container                                         bool // started by the test, not E2E_HOST
}

func TestE2E(t *testing.T) {
	tg := hostUnderTest(t)
	bin := buildBinary(t)
	p := newProject(t, tg, bin, domain)
	check := hostCheck{tg, domain}
	second, checkSecond := newProject(t, tg, bin, secondDomain), hostCheck{tg, secondDomain}
	var secrets map[string]string // from the last ci setup or rotate

	steps := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"init installs the host and the helper", func(t *testing.T) {
			// Behind Docker's port mapping, sshd listens on another port than DEPLOY_PORT, so
			// every later step proves that the firewall let us in.
			p.set("DEPLOY_UFW", strconv.FormatBool(tg.container))
			p.mustRun(t, withSudo, "init", "--force")
			if st := p.status(t); !st.Initialized || st.Privilege != "helper" {
				t.Fatalf("status after init: %+v", st)
			}
			if out := check.sudo(t, "ufw status"); tg.container && !strings.Contains(out, "Status: active") {
				t.Fatalf("ufw status: %s", out)
			}
		}},
		{"deploy v1 needs no sudo password", func(t *testing.T) {
			// Like migrations on a first deploy, this needs the database that has just been created.
			p.set("DEPLOY_RELEASE_CMD", "wget -q -O /dev/null http://db:5432/hostname")
			p.set("APP_VERSION", "v1")
			p.mustRun(t, nil, "deploy", "--force")
			check.serves(t, "v1")
			p.set("DEPLOY_RELEASE_CMD", "none")
		}},
		{"deploy v2 switches slots and updates the worker", func(t *testing.T) {
			p.set("APP_VERSION", "v2")
			p.mustRun(t, nil, "deploy", "--force")
			check.serves(t, "v2")
			st := p.status(t)
			if st.State.ActiveSlot != "green" || !strings.HasSuffix(check.run(t, "docker inspect --format '{{.Config.Image}}' "+site+"-worker-1"), st.State.ActiveImage+"\n") {
				t.Fatalf("after deploy 2: %+v", st.State)
			}
		}},
		{"a deploy under load drops no request and leaves the database alone", func(t *testing.T) {
			database := check.containerID(t, "db")
			if check.containerID(t, "reports") == "" {
				t.Fatal("the reports sidecar does not run")
			}
			p.compose = strings.ReplaceAll(p.compose, "GENERATION: 1", "GENERATION: 2")
			p.compose, _, _ = strings.Cut(p.compose, "  reports:")
			p.set("APP_VERSION", "v2-load")
			check.underLoad(t, func() { p.mustRun(t, nil, "deploy", "--force") })
			check.serves(t, "v2-load")
			if id := check.containerID(t, "db"); id != database {
				t.Fatalf("the deploy replaced the database container %s with %s", database, id)
			}
			if id := check.containerID(t, "reports"); id != "" {
				t.Fatalf("the sidecar that left the compose file still runs: %s", id)
			}
			p.mustRun(t, nil, "deploy", "--force", "--recreate-backing")
			if id := check.containerID(t, "db"); id == database || id == "" {
				t.Fatalf("--recreate-backing left the database container as it was: %q", id)
			}
			p.set("APP_VERSION", "v2")
			p.mustRun(t, nil, "deploy", "--force")
		}},
		{"a failing release command changes nothing", func(t *testing.T) {
			p.set("APP_VERSION", "v3")
			p.set("DEPLOY_RELEASE_CMD", "echo migrating; exit 3")
			out, err := p.run(t, nil, "deploy", "--force")
			if err == nil || !strings.Contains(out, "release command failed") {
				t.Fatalf("deploy = %v\n%s", err, out)
			}
			check.serves(t, "v2")
			check.noStagedFiles(t)
		}},
		{"a release command runs once before the slot starts", func(t *testing.T) {
			p.set("DEPLOY_RELEASE_CMD", "echo release-step-ran")
			out := p.mustRun(t, nil, "deploy", "--force")
			if strings.Count(out, "\n    release-step-ran\n") != 1 {
				t.Fatalf("release command output:\n%s", out)
			}
			check.serves(t, "v3")
			p.set("DEPLOY_RELEASE_CMD", "")
		}},
		{"a deploy killed during its health check leaves the live release serving", func(t *testing.T) {
			p.set("APP_VERSION", "v4")
			p.set("START_DELAY", "60")
			p.killDuring(t, "Waiting for http://127.0.0.1:", "deploy", "--force")
			check.serves(t, "v3")
			p.set("START_DELAY", "0")
			p.mustRun(t, nil, "deploy", "--force") // the lock died with the killed process
			check.serves(t, "v4")
			check.noStagedFiles(t)
		}},
		{"a deploy cut off after moving traffic is repaired without downtime", func(t *testing.T) {
			// What a deploy killed before it saved state.json leaves behind: the new slot
			// runs and serves, but state.json names the old one.
			st := p.status(t).State
			idle, port := "green", st.GreenPort
			if st.ActiveSlot == "green" {
				idle, port = "blue", st.BluePort
			}
			check.run(t, "docker start "+site+"-app-"+idle+"-1")
			check.await(t, func(string, int) bool {
				_, err := check.exec(t, fmt.Sprintf("curl -sf http://127.0.0.1:%d/", port))
				return err == nil
			}, "the idle slot to start")
			upstream := fmt.Sprintf("upstream %s-backend {\n    server 127.0.0.1:%d;\n}\n", site, port)
			check.run(t, fmt.Sprintf("echo upstream %s | sudo -n /usr/local/libexec/local-deploy/helper nginx-apply %s %s",
				base64.StdEncoding.EncodeToString([]byte(upstream)), deployPath, site))
			check.serves(t, "v3") // the release before the live one

			p.set("APP_VERSION", "v4-repaired")
			check.underLoad(t, func() {
				if out := p.mustRun(t, nil, "deploy", "--force"); !strings.Contains(out, "an earlier command was cut off") {
					t.Error("the deploy did not notice")
				}
			})
			check.serves(t, "v4-repaired")
			p.set("APP_VERSION", "v3")
			p.mustRun(t, nil, "deploy", "--force")
			p.set("APP_VERSION", "v4")
			p.mustRun(t, nil, "deploy", "--force")
		}},
		{"rollback serves the previous release", func(t *testing.T) {
			p.mustRun(t, nil, "rollback", "--force")
			check.serves(t, "v3")
		}},
		{"ci setup: a CI deploy with the restricted key, the CI config and the host pin", func(t *testing.T) {
			p.set("APP_VERSION", "v4-ci")
			secrets = p.ciSetup(t, nil, "ci", "setup", "--provider", "github", "--secret-scope", "environment", "--force")
			if _, ok := secrets["DEPLOY_SUDO_PASSWORD"]; ok || strings.Contains(secrets["DEPLOY_CONFIG"], "SSH_KEY_FILE") {
				t.Fatalf("helper mode: unexpected secrets %v", slices.Sorted(maps.Keys(secrets)))
			}
			p.set("APP_VERSION", "v-local") // the CI config has its own copy: v4-ci
			p.mustRunCI(t, secrets, "deploy", "--force")
			check.serves(t, "v4-ci")
			if st := p.status(t); st.State.Release.CIProvider != "ci" {
				t.Fatalf("the release does not record CI: %+v", st.State)
			}
		}},
		{"the CI key opens tunnels only to the site's health ports", func(t *testing.T) {
			st := p.status(t)
			live := st.State.BluePort
			if st.State.ActiveSlot == "green" {
				live = st.State.GreenPort
			}
			c, err := check.dial(t, []byte(secrets["DEPLOY_SSH_KEY"]))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			conn, err := c.DialTCP(t.Context(), "127.0.0.1:"+strconv.Itoa(live))
			if err != nil {
				t.Fatalf("tunnel to the live health port %d: %v", live, err)
			}
			_ = conn.Close()
			if _, err := c.DialTCP(t.Context(), "127.0.0.1:22"); err == nil || !strings.Contains(err.Error(), "prohibited") {
				t.Fatalf("tunnel to port 22 = %v, want administratively prohibited", err)
			}
			if out, err := c.Run(t.Context(), "echo commands-run"); err != nil || out != "commands-run\n" {
				t.Fatalf("a command with the CI key = %q, %v", out, err)
			}
		}},
		{"ci rotate in sudo mode: a CI deploy with the sudo password secret", func(t *testing.T) {
			old := secrets["DEPLOY_SSH_KEY"]
			p.set("APP_VERSION", "v4-ci-sudo")
			secrets = p.ciSetup(t, withSudo, "ci", "rotate", "--provider", "gitlab", "--privilege", "sudo", "--force")
			if secrets["DEPLOY_SUDO_PASSWORD"] == "" || !strings.Contains(secrets["DEPLOY_CONFIG"], "DEPLOY_PRIVILEGE=sudo") {
				t.Fatalf("sudo mode: secrets %v", slices.Sorted(maps.Keys(secrets)))
			}
			if c, err := check.dial(t, []byte(old)); err == nil {
				c.Close()
				t.Fatal("the rotated-out key still logs in")
			}
			p.mustRunCI(t, secrets, "deploy", "--force")
			check.serves(t, "v4-ci-sudo")
			if out := p.mustRun(t, nil, "ci", "list"); strings.Count(out, "SHA256:") != 1 {
				t.Fatalf("ci list after rotate:\n%s", out)
			}
		}},
		{"ci revoke removes the key", func(t *testing.T) {
			p.mustRun(t, nil, "ci", "revoke", "--all")
			if out, err := p.runCI(t, secrets, "status"); err == nil || !strings.Contains(out, "unable to authenticate") {
				t.Fatalf("status with a revoked key = %v\n%s", err, out)
			}
		}},
		{"a certificate follows the site's aliases and renews", func(t *testing.T) {
			defer check.startCA(t, domain, "www."+domain)()
			p.mustRun(t, nil, "deploy", "--force")
			p.mustRun(t, withSudo, "ssl", "--force")
			check.certifies(t, domain)

			p.set("DEPLOY_DOMAIN_ALIASES", "www."+domain)
			if out := p.mustRun(t, nil, "deploy", "--force"); !strings.Contains(out, "run `local-deploy ssl`") {
				t.Fatal("the deploy does not say that the certificate lacks the new alias")
			}
			p.mustRun(t, withSudo, "ssl", "--force")
			check.certifies(t, domain, "www."+domain)

			p.set("DEPLOY_DOMAIN_ALIASES", "")
			p.mustRun(t, withSudo, "deploy", "--force", "--setup-ssl")
			check.certifies(t, domain)

			before := check.servedCert(t).SerialNumber
			check.sudo(t, "certbot renew --force-renewal --no-random-sleep-on-renew")
			check.await(t, func(string, int) bool { return check.servedCert(t).SerialNumber.Cmp(before) != 0 }, "nginx to serve the renewed certificate")
			p.set("APP_VERSION", "v4-tls")
			check.underLoad(t, func() { p.mustRun(t, nil, "deploy", "--force") })
			check.serves(t, "v4-tls")
		}},
		{"a second site gets its own ports and leaves the first alone", func(t *testing.T) {
			second.set("APP_VERSION", "second")
			check.underLoad(t, func() {
				second.mustRun(t, withSudo, "init", "--force")
				second.mustRun(t, nil, "deploy", "--force")
			})
			checkSecond.serves(t, "second")
			check.serves(t, "v4-tls")
			if a, b := p.status(t).State, second.status(t).State; a.BluePort == b.BluePort || a.GreenPort == b.GreenPort {
				t.Fatalf("the sites share ports: %+v and %+v", a, b)
			}
		}},
		{"both sites come back when Docker and nginx restart", func(t *testing.T) {
			check.sudo(t, "systemctl restart docker nginx")
			check.serves(t, "v4-tls")
			checkSecond.serves(t, "second")
		}},
		{"destroying one site keeps the other", func(t *testing.T) {
			second.mustRun(t, nil, "destroy", "--force")
			second.mustRun(t, withSudo, "cleanup", "--force")
			checkSecond.refused(t)
			check.serves(t, "v4-tls")
		}},
		{"destroy takes the site offline and deploy brings it back", func(t *testing.T) {
			p.mustRun(t, nil, "destroy", "--force")
			check.refused(t)
			p.set("APP_VERSION", "v5")
			p.mustRun(t, nil, "deploy", "--force")
			check.serves(t, "v5")
		}},
		{"sudo mode needs the password and works with it", func(t *testing.T) {
			p.set("DEPLOY_PRIVILEGE", "sudo")
			if out, err := p.run(t, nil, "deploy", "--force"); err == nil || !strings.Contains(out, "DEPLOY_SUDO_PASSWORD") {
				t.Fatalf("sudo-mode deploy without a password = %v\n%s", err, out)
			}
			p.set("APP_VERSION", "v6")
			p.mustRun(t, withSudo, "deploy", "--force")
			check.serves(t, "v6")
			if st := p.statusWith(t, withSudo); st.Privilege != "sudo" {
				t.Fatalf("privilege = %q", st.Privilege)
			}
			p.set("DEPLOY_PRIVILEGE", "")
		}},
		{"cleanup deletes everything after destroy", func(t *testing.T) {
			p.mustRun(t, nil, "destroy", "--force")
			p.mustRun(t, withSudo, "cleanup", "--force")
			if out := check.run(t, "test -e "+deployPath+"/"+site+" && echo present || echo gone"); out != "gone\n" {
				t.Fatalf("site directory after cleanup: %s", out)
			}
			if out := check.sudo(t, "ls /etc/letsencrypt/live"); strings.Contains(out, domain) {
				t.Fatalf("certificates after cleanup: %s", out)
			}
			if out := check.run(t, "docker volume ls -q --filter label=com.docker.compose.project="+site); out != "" {
				t.Fatalf("volumes after cleanup: %s", out)
			}
			check.refused(t)
		}},
	}
	for _, step := range steps {
		if !t.Run(step.name, step.run) {
			t.FailNow() // later steps depend on this one
		}
	}
}

// hostUnderTest returns the host from E2E_HOST, or starts a container.
func hostUnderTest(t *testing.T) target {
	if host := os.Getenv("E2E_HOST"); host != "" {
		port, err := strconv.Atoi(cmp.Or(os.Getenv("E2E_PORT"), "22"))
		if err != nil {
			t.Fatal(err)
		}
		return target{host: host, port: port, user: cmp.Or(os.Getenv("E2E_USER"), "deploy"),
			keyFile: os.Getenv("E2E_KEY_FILE"), knownHostsFile: os.Getenv("E2E_KNOWN_HOSTS_FILE"),
			sudoPassword: os.Getenv("E2E_SUDO_PASSWORD")}
	}
	return startContainer(t, cmp.Or(os.Getenv("E2E_BASE"), "ubuntu:24.04"))
}

// startContainer starts a systemd host container with the test's SSH key authorized.
func startContainer(t *testing.T, base string) target {
	image := "local-deploy-e2e-host:" + strings.NewReplacer(":", "-", "/", "-").Replace(base)
	docker(t, "build", "-q", "--build-arg", "BASE="+base, "-t", image, "testdata/host")
	name := fmt.Sprintf("local-deploy-e2e-%d", time.Now().UnixNano())
	// Docker's and containerd's stores get their own volumes: overlayfs cannot be nested in
	// the container's own overlayfs root.
	docker(t, "run", "-d", "--name", name, "--privileged", "--cgroupns=host",
		"-v", "/sys/fs/cgroup:/sys/fs/cgroup:rw", "-v", "/var/lib/docker", "-v", "/var/lib/containerd",
		"--tmpfs", "/run", "--tmpfs", "/run/lock", "-p", "127.0.0.1::22", image)
	t.Cleanup(func() {
		if t.Failed() && os.Getenv("E2E_KEEP") != "" {
			t.Logf("kept the host container %s", name)
			return
		}
		_ = exec.Command("docker", "rm", "-f", "-v", name).Run()
	})

	mapped, _, _ := strings.Cut(strings.TrimSpace(docker(t, "port", name, "22/tcp")), "\n")
	port, err := strconv.Atoi(mapped[strings.LastIndexByte(mapped, ':')+1:])
	if err != nil {
		t.Fatalf("docker port: %q", mapped)
	}

	dir := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(dir, "id_ed25519")
	writeFile(t, keyFile, string(pem.EncodeToMemory(block)), 0o600)
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	authorize := exec.Command("docker", "exec", "-i", name, "sh", "-c",
		"cat > /home/deploy/.ssh/authorized_keys && chown deploy:deploy /home/deploy/.ssh/authorized_keys && chmod 600 /home/deploy/.ssh/authorized_keys")
	authorize.Stdin = strings.NewReader(string(ssh.MarshalAuthorizedKey(sshPub)))
	if out, err := authorize.CombinedOutput(); err != nil {
		t.Fatalf("authorize the key: %v\n%s", err, out)
	}

	var hostKey string
	for deadline := time.Now().Add(90 * time.Second); ; {
		out, err := exec.Command("docker", "exec", name, "sh", "-c",
			"systemctl is-system-running --wait >/dev/null 2>&1; cat /etc/ssh/ssh_host_ed25519_key.pub").Output()
		if err == nil && len(out) > 0 {
			hostKey = strings.Join(strings.Fields(string(out))[:2], " ")
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the host container did not boot: %v", err)
		}
		time.Sleep(2 * time.Second)
	}
	knownHosts := filepath.Join(dir, "known_hosts")
	writeFile(t, knownHosts, fmt.Sprintf("[127.0.0.1]:%d %s\n", port, hostKey), 0o600)
	return target{host: "127.0.0.1", port: port, user: "deploy", keyFile: keyFile, knownHostsFile: knownHosts, sudoPassword: sudoPassword, container: true}
}

func docker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func writeFile(t *testing.T, name, content string, perm os.FileMode) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

func buildBinary(t *testing.T) string {
	bin := filepath.Join(t.TempDir(), "local-deploy")
	if out, err := exec.Command("go", "build", "-o", bin, "..").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

// project is an app in a temporary directory, outside any git repository. It uses the spa
// driver, whose rollback needs no terminal; the guarded drivers' prompt is unit-tested.
type project struct {
	dir, bin string
	tg       target
	env      map[string]string // the env file's settings
	compose  string            // docker-compose.deploy.yml
}

// The app serves APP_VERSION, after START_DELAY seconds. Under init it dies at once on
// SIGTERM, the worst case for requests in flight. Two sidecars run the same image, and a
// backing service stands in for a database, which needs a while before it answers.
const dockerfile = `FROM busybox:1.37
ARG APP_VERSION=dev
RUN adduser -D -H -u 10001 app && mkdir -p /www && echo "$APP_VERSION" > /www/index.html
USER 10001:10001
EXPOSE 8080
CMD ["sh", "-c", "sleep ${START_DELAY:-0}; exec httpd -f -p 8080 -h /www"]
`

const composeFile = `volumes:
  db_data:
services:
  app:
    build: .
    init: true
    depends_on: [db]
  db:
    image: busybox:1.37
    init: true
    command: ["sh", "-c", "sleep 4; exec httpd -f -p 5432 -h /etc"]
    healthcheck:
      test: ["CMD", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1:5432/hostname"]
      interval: 1s
      retries: 30
    environment:
      GENERATION: 1
    volumes:
      - db_data:/data
  worker:
    image: ${APP_IMAGE}
    init: true
    command: ["sleep", "infinity"]
    depends_on: [app, db]
  reports:
    image: ${APP_IMAGE}
    init: true
    command: ["sleep", "infinity"]
`

func newProject(t *testing.T, tg target, bin, domain string) *project {
	p := &project{dir: t.TempDir(), bin: bin, tg: tg, compose: composeFile}
	writeFile(t, filepath.Join(p.dir, "Dockerfile"), dockerfile, 0o644)
	writeFile(t, filepath.Join(p.dir, ".dockerignore"), ".env.deploy*\n", 0o644)
	p.env = map[string]string{
		"DEPLOY_APP":                  "spa",
		"DEPLOY_HOST":                 tg.host,
		"DEPLOY_PORT":                 strconv.Itoa(tg.port),
		"DEPLOY_USER":                 tg.user,
		"DEPLOY_DOMAIN":               domain,
		"DEPLOY_PATH":                 deployPath,
		"DEPLOY_SSH_KEY_FILE":         tg.keyFile,
		"DEPLOY_SSH_KNOWN_HOSTS_FILE": tg.knownHostsFile,
		"DEPLOY_UFW":                  "false",
		"DEPLOY_BUILD_ARGS":           "APP_VERSION",
		"DEPLOY_HEALTH_TIMEOUT":       "120",
		"DEPLOY_HEALTH_INITIAL_DELAY": "0",
		"DEPLOY_HEALTH_INTERVAL":      "1",
		"APP_VERSION":                 "v0",
		"START_DELAY":                 "0",
	}
	return p
}

// set changes one env file value; "" removes the key.
func (p *project) set(key, value string) {
	if value == "" {
		delete(p.env, key)
	} else {
		p.env[key] = value
	}
}

func (p *project) writeEnv(t *testing.T) {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(p.env)) {
		fmt.Fprintf(&b, "%s=%q\n", k, p.env[k])
	}
	writeFile(t, filepath.Join(p.dir, ".env.deploy.e2e"), b.String(), 0o600)
	writeFile(t, filepath.Join(p.dir, "docker-compose.deploy.yml"), p.compose, 0o644)
}

// ciVars are the variables by which local-deploy detects CI.
var ciVars = []string{"CI", "GITHUB_ACTIONS", "GITLAB_CI"}

// withSudo passes the sudo password in the process environment, as a CI secret would.
var withSudo = []string{"DEPLOY_SUDO_PASSWORD=" + sudoPassword}

func (p *project) command(ctx context.Context, t *testing.T, extraEnv []string, args ...string) *exec.Cmd {
	p.writeEnv(t)
	if !slices.Contains(args, "--config") {
		args = append(args, "-e", "e2e")
	}
	cmd := exec.CommandContext(ctx, p.bin, args...)
	cmd.Dir = p.dir
	// The run starts from the local workflow: no credentials and no CI in the environment,
	// even when the test itself runs in CI. Steps that model CI add them back.
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "DEPLOY_") && !slices.Contains(ciVars, name) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	if p.tg.sudoPassword != sudoPassword {
		extraEnv = slices.Clone(extraEnv)
		for i, kv := range extraEnv {
			if strings.HasPrefix(kv, "DEPLOY_SUDO_PASSWORD=") {
				extraEnv[i] = "DEPLOY_SUDO_PASSWORD=" + p.tg.sudoPassword
			}
		}
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

func (p *project) run(t *testing.T, extraEnv []string, args ...string) (string, error) {
	t.Helper()
	out, err := p.command(t.Context(), t, extraEnv, args...).CombinedOutput()
	t.Logf("local-deploy %s:\n%s", strings.Join(args, " "), out)
	return string(out), err
}

func (p *project) mustRun(t *testing.T, extraEnv []string, args ...string) string {
	t.Helper()
	out, err := p.run(t, extraEnv, args...)
	if err != nil {
		t.Fatalf("local-deploy %s: %v", strings.Join(args, " "), err)
	}
	return out
}

// ciSetup runs `ci setup` or `ci rotate` with -o json and returns the secrets it created,
// named as local-deploy reads them.
func (p *project) ciSetup(t *testing.T, extraEnv []string, args ...string) map[string]string {
	t.Helper()
	cmd := p.command(t.Context(), t, extraEnv, append(args, "-o", "json")...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	t.Logf("local-deploy %s:\n%s", strings.Join(args, " "), stderr.String())
	if err != nil {
		t.Fatalf("local-deploy %s: %v", strings.Join(args, " "), err)
	}
	var r struct {
		CI struct {
			Secrets []struct{ Name, Value string }
		}
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("ci JSON: %v\n%s", err, out)
	}
	secrets := map[string]string{}
	for _, s := range r.CI.Secrets {
		secrets[strings.TrimSuffix(s.Name, "_FILE")] = s.Value // GitLab's File variables
	}
	if secrets["DEPLOY_CONFIG"] == "" || secrets["DEPLOY_SSH_KEY"] == "" || secrets["DEPLOY_SSH_KNOWN_HOSTS"] == "" {
		t.Fatalf("ci secrets: %v", slices.Sorted(maps.Keys(secrets)))
	}
	return secrets
}

// runCI runs local-deploy as a pipeline would, with the secrets from ciSetup: CI=true, the
// CI config in a private file outside the project, and credentials in the environment.
func (p *project) runCI(t *testing.T, secrets map[string]string, args ...string) (string, error) {
	t.Helper()
	config := filepath.Join(t.TempDir(), "ci.env")
	writeFile(t, config, secrets["DEPLOY_CONFIG"], 0o600)
	env := []string{"CI=true", "DEPLOY_SSH_KEY=" + secrets["DEPLOY_SSH_KEY"], "DEPLOY_SSH_KNOWN_HOSTS=" + secrets["DEPLOY_SSH_KNOWN_HOSTS"]}
	if pw, ok := secrets["DEPLOY_SUDO_PASSWORD"]; ok {
		env = append(env, "DEPLOY_SUDO_PASSWORD="+pw)
	}
	out, err := p.command(t.Context(), t, env, append(args, "--config", config)...).CombinedOutput()
	t.Logf("local-deploy %s (as CI):\n%s", strings.Join(args, " "), out)
	return string(out), err
}

func (p *project) mustRunCI(t *testing.T, secrets map[string]string, args ...string) {
	t.Helper()
	if _, err := p.runCI(t, secrets, args...); err != nil {
		t.Fatalf("local-deploy %s (as CI): %v", strings.Join(args, " "), err)
	}
}

// killDuring runs the command and kills it with SIGKILL once its output contains marker.
func (p *project) killDuring(t *testing.T, marker string, args ...string) {
	t.Helper()
	cmd := p.command(t.Context(), t, nil, args...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = cmd.Wait(); _ = pw.Close() }()
	var seen strings.Builder
	scanner := bufio.NewScanner(pr)
	for scanner.Scan() {
		seen.WriteString(scanner.Text() + "\n")
		if strings.Contains(scanner.Text(), marker) {
			_ = cmd.Process.Kill()
			_, _ = io.Copy(io.Discard, pr)
			t.Logf("killed local-deploy %s after:\n%s", strings.Join(args, " "), seen.String())
			return
		}
	}
	t.Fatalf("local-deploy %s ended before %q:\n%s", strings.Join(args, " "), marker, seen.String())
}

type statusReport struct {
	Initialized bool   `json:"initialized"`
	Privilege   string `json:"privilege"`
	State       struct {
		ActiveSlot  string `json:"active_slot"`
		ActiveImage string `json:"active_image"`
		BluePort    int    `json:"blue_port"`
		GreenPort   int    `json:"green_port"`
		Release     struct {
			CIProvider string `json:"ci_provider"`
		} `json:"release"`
	} `json:"state"`
}

func (p *project) status(t *testing.T) statusReport { return p.statusWith(t, nil) }

func (p *project) statusWith(t *testing.T, extraEnv []string) statusReport {
	t.Helper()
	cmd := p.command(t.Context(), t, extraEnv, "status", "--output", "json")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	var r struct{ Status statusReport }
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatalf("status JSON: %v\n%s", err, out)
	}
	return r.Status
}

// hostCheck runs read-only commands on the host as the deploy user. Each command uses a
// new connection, so it sees group memberships that init added.
type hostCheck struct {
	tg     target
	domain string // the site to request
}

func (h hostCheck) exec(t *testing.T, cmd string) (string, error) {
	t.Helper()
	key, err := os.ReadFile(h.tg.keyFile)
	if err != nil {
		t.Fatal(err)
	}
	c, err := h.dial(t, key)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	return c.Run(t.Context(), cmd)
}

// dial connects as the deploy user with the private key, such as a CI key.
func (h hostCheck) dial(t *testing.T, key []byte) (*remote.Client, error) {
	t.Helper()
	known, err := os.ReadFile(h.tg.knownHostsFile)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := remote.PinnedHostKeys(known)
	if err != nil {
		t.Fatal(err)
	}
	return remote.Dial(t.Context(), remote.Options{Host: h.tg.host, Port: h.tg.port, User: h.tg.user,
		Auth: remote.KeyAuth{Key: key, AgentSocket: "/nonexistent"}, HostKeys: keys})
}

func (h hostCheck) run(t *testing.T, cmd string) string {
	t.Helper()
	out, err := h.exec(t, cmd)
	if err != nil {
		t.Fatalf("%s: %v", cmd, err)
	}
	return out
}

// sudo runs cmd on the host as root.
func (h hostCheck) sudo(t *testing.T, cmd string) string {
	t.Helper()
	return h.run(t, "echo "+remote.Quote(h.tg.sudoPassword)+" | sudo -S -p '' sh -c "+remote.Quote(cmd))
}

// containerID returns the running container of a compose service, or "".
func (h hostCheck) containerID(t *testing.T, service string) string {
	t.Helper()
	return strings.TrimSpace(h.run(t, "docker ps -q --filter label=com.docker.compose.project="+site+" --filter label=com.docker.compose.service="+service))
}

// curl is a curl command that finds the site on the host itself, over HTTP or HTTPS.
func (h hostCheck) curl() string {
	return fmt.Sprintf("curl -sk -m 5 --resolve %[1]s:80:127.0.0.1 --resolve %[1]s:443:127.0.0.1", h.domain)
}

// get requests the site from nginx on the host, following the redirect to HTTPS if there
// is one, and returns curl's output and exit code.
func (h hostCheck) get(t *testing.T) (string, int) {
	t.Helper()
	out := h.run(t, h.curl()+" -L http://"+h.domain+"/; echo \"\nexit=$?\"")
	i := strings.LastIndex(out, "\nexit=")
	n, _ := strconv.Atoi(strings.TrimSpace(out[i+len("\nexit="):]))
	return strings.TrimSpace(out[:i]), n
}

// underLoad runs fn while clients on the host request the site without pause, some with a
// connection per request and some reusing theirs, and fails if any request fails. They use
// HTTP/1.1: on every nginx reload, whoever causes it, curl 7 reports the HTTP/2 connections
// that nginx closes as failed requests instead of retrying them, as browsers and curl 8 do.
func (h hostCheck) underLoad(t *testing.T, fn func()) {
	t.Helper()
	scheme := "http"
	if out := h.run(t, h.curl()+" -o /dev/null -w '%{redirect_url}' http://"+h.domain+"/"); strings.HasPrefix(out, "https:") {
		scheme = "https"
	}
	stop := fmt.Sprintf("/tmp/e2e-stop-%d", time.Now().UnixNano())
	url := scheme + "://" + h.domain + "/"
	client := func(url string) string {
		return fmt.Sprintf("(while [ ! -e %s ]; do %s --http1.1 -o /dev/null -w '%%{http_code} %%{errormsg}\\n' '%s'; done) &", stop, h.curl(), url)
	}
	load := "{ " + strings.Repeat(client(url)+" ", 3) + strings.Repeat(client(url+"?[1-100]")+" ", 3) + "wait; } | sort | uniq -c"
	result := make(chan string, 1)
	go func() {
		out, err := h.exec(t, load)
		if err != nil {
			out += err.Error()
		}
		result <- out
	}()
	time.Sleep(time.Second)
	fn()
	time.Sleep(time.Second)
	h.run(t, "touch "+stop)
	out := strings.TrimSpace(<-result)
	t.Logf("requests during the step, by status:\n%s", out)
	if fields := strings.Fields(out); len(fields) != 2 || fields[1] != "200" {
		t.Fatalf("requests failed:\n%s", out)
	}
}

// await polls nginx for a few seconds, because `systemctl reload nginx` returns before the
// old worker processes have stopped serving the previous configuration.
func (h hostCheck) await(t *testing.T, ok func(body string, code int) bool, want string) {
	t.Helper()
	var body string
	var code int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		if body, code = h.get(t); ok(body, code) {
			return
		}
	}
	files, _ := h.exec(t, "ls -l /etc/nginx/sites-enabled /etc/nginx/conf.d; ps -o pid,args -C nginx")
	t.Fatalf("nginx answered %q (curl exit %d), want %s\n%s", body, code, want, files)
}

func (h hostCheck) serves(t *testing.T, version string) {
	t.Helper()
	h.await(t, func(body string, code int) bool { return code == 0 && body == version }, strconv.Quote(version))
}

// refused checks that nginx's catch-all closes the connection without an answer (444).
func (h hostCheck) refused(t *testing.T) {
	t.Helper()
	h.await(t, func(_ string, code int) bool { return code == 52 }, "no response") // curl: empty reply
}

func (h hostCheck) noStagedFiles(t *testing.T) {
	t.Helper()
	out := h.run(t, "cd "+deployPath+"/"+site+" && ls -a . shared")
	for _, f := range []string{"docker-compose.yml.next", "docker-compose.release.yml", ".env.next"} {
		if strings.Contains(out, f) {
			t.Fatalf("staged file %s left behind:\n%s", f, out)
		}
	}
}
