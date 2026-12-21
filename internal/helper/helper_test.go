package helper_test

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/helper"
)

// sandbox is a copy of the helper whose locations point into a temporary directory, with
// stub nginx, systemctl, chown, openssl and certbot commands that log their arguments.
type sandbox struct {
	t      *testing.T
	shell  string
	dir    string
	script string
	root   string // a registered DEPLOY_PATH
}

// forEachShell runs test under sh and, where installed, dash: Ubuntu's /bin/sh.
func forEachShell(t *testing.T, test func(t *testing.T, shell string)) {
	for _, shell := range []string{"sh", "dash"} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				t.Skipf("%s is not installed", shell)
			}
			test(t, shell)
		})
	}
}

func newSandbox(t *testing.T, shell string) *sandbox {
	t.Helper()
	dir := t.TempDir()
	sb := &sandbox{t: t, shell: shell, dir: dir, root: filepath.Join(dir, "deployments")}
	for _, d := range []string{"bin", "etc", "conf.d", "available", "enabled", "letsencrypt/live", "deployments"} {
		mustMkdir(t, filepath.Join(dir, d))
	}
	stub := func(name, body string) {
		script := "#!/bin/sh\necho \"" + name + " $*\" >>" + filepath.Join(dir, "log") + "\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("nginx", "[ ! -e "+filepath.Join(dir, "nginx-fails")+" ] || { echo 'nginx: [emerg] bad config' >&2; exit 1; }")
	stub("systemctl", "")
	stub("chown", "")
	stub("openssl", "echo 'notAfter=Feb 11 00:00:00 2027 GMT'")
	stub("certbot", "")

	locations := map[string]string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin": "PATH=" + filepath.Join(dir, "bin") + ":/usr/bin:/bin",
		"DEPLOY_PATHS=/etc/local-deploy/deploy-paths":                       "DEPLOY_PATHS=" + filepath.Join(dir, "etc/deploy-paths"),
		"NGINX_CONF_D=/etc/nginx/conf.d":                                    "NGINX_CONF_D=" + filepath.Join(dir, "conf.d"),
		"NGINX_AVAILABLE=/etc/nginx/sites-available":                        "NGINX_AVAILABLE=" + filepath.Join(dir, "available"),
		"NGINX_ENABLED=/etc/nginx/sites-enabled":                            "NGINX_ENABLED=" + filepath.Join(dir, "enabled"),
		"LETSENCRYPT=/etc/letsencrypt":                                      "LETSENCRYPT=" + filepath.Join(dir, "letsencrypt"),
	}
	script := helper.Script
	for line, replacement := range locations {
		if !strings.Contains(script, "\n"+line+"\n") {
			t.Fatalf("helper.sh no longer has the line %q", line)
		}
		script = strings.Replace(script, "\n"+line+"\n", "\n"+replacement+"\n", 1)
	}
	sb.script = filepath.Join(dir, "helper")
	if err := os.WriteFile(sb.script, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	sb.write("etc/deploy-paths", "/opt/other\n"+sb.root+"\n")
	return sb
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func (sb *sandbox) write(rel, content string) {
	sb.t.Helper()
	name := filepath.Join(sb.dir, rel)
	mustMkdir(sb.t, filepath.Dir(name))
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		sb.t.Fatal(err)
	}
}

func (sb *sandbox) read(rel string) string {
	data, _ := os.ReadFile(filepath.Join(sb.dir, rel))
	return string(data)
}

// site creates a site directory with the state.json local-deploy writes.
func (sb *sandbox) site(name, domain string) {
	sb.write("deployments/"+name+"/state.json", "{\n  \"schema_version\": 1,\n  \"domain\": \""+domain+"\",\n  \"app_type\": \"spa\"\n}\n")
}

func (sb *sandbox) run(stdin string, args ...string) (string, error) {
	sb.t.Helper()
	cmd := exec.Command(sb.shell, append([]string{sb.script}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func (sb *sandbox) log() string { return sb.read("log") }

func bundle(upstream, site string) string {
	b := "upstream " + base64.StdEncoding.EncodeToString([]byte(upstream)) + "\n"
	if site != "" {
		b += "site " + base64.StdEncoding.EncodeToString([]byte(site)) + "\n"
	}
	return b
}

func TestVersion(t *testing.T) { forEachShell(t, testVersion) }

func testVersion(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	out, err := sb.run("", helper.Version)
	if err != nil || strings.TrimSpace(out) != helper.ProtocolString {
		t.Fatalf("version = %q, %v; want %s", out, err, helper.ProtocolString)
	}
	if !strings.Contains(helper.Script, "\nPROTOCOL="+helper.ProtocolString+"\n") {
		t.Fatal("helper.Protocol and PROTOCOL in helper.sh differ")
	}
}

// Site actions accept only registered roots and real site directories.
func TestSiteValidation(t *testing.T) { forEachShell(t, testSiteValidation) }

func testSiteValidation(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("app_example_com", "app.example.com")
	mustMkdir(t, filepath.Join(sb.root, "no_state"))
	if err := os.Symlink(filepath.Join(sb.root, "app_example_com"), filepath.Join(sb.root, "linked")); err != nil {
		t.Fatal(err)
	}
	sb.site("state_link", "x.example.com")
	statePath := filepath.Join(sb.root, "state_link", "state.json")
	_ = os.Remove(statePath)
	if err := os.Symlink(filepath.Join(sb.root, "app_example_com", "state.json"), statePath); err != nil {
		t.Fatal(err)
	}
	unlisted := filepath.Join(sb.dir, "elsewhere")
	mustMkdir(t, filepath.Join(unlisted, "app_example_com"))

	for name, args := range map[string][]string{
		"unlisted root":       {unlisted, "app_example_com"},
		"relative root":       {"deployments", "app_example_com"},
		"root with ..":        {sb.root + "/../deployments", "app_example_com"},
		"root with //":        {sb.dir + "//deployments", "app_example_com"},
		"site with slash":     {sb.root, "app_example_com/data"},
		"site with ..":        {sb.root, ".."},
		"site upper case":     {sb.root, "App"},
		"empty site":          {sb.root, ""},
		"site without state":  {sb.root, "no_state"},
		"missing site":        {sb.root, "missing"},
		"symlinked site":      {sb.root, "linked"},
		"symlinked state":     {sb.root, "state_link"},
		"root with shell":     {sb.root + ";touch x", "app_example_com"},
		"root with a newline": {sb.root + "\n/opt/other", "app_example_com"},
	} {
		if out, err := sb.run("", append([]string{helper.NginxRemove}, args...)...); err == nil {
			t.Errorf("%s: nginx-remove %q succeeded:\n%s", name, args, out)
		}
	}
	if log := sb.log(); log != "" {
		t.Fatalf("refused actions ran commands:\n%s", log)
	}
	for _, args := range [][]string{{}, {helper.NginxApply, sb.root}, {"shell", "id"}, {helper.Version, "x"}} {
		if _, err := sb.run("", args...); err == nil {
			t.Errorf("helper %q succeeded", args)
		}
	}
}

func TestNginxApply(t *testing.T) { forEachShell(t, testNginxApply) }

func testNginxApply(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("app_example_com", "app.example.com")

	out, err := sb.run(bundle("upstream v1\n", "site v1\n"), helper.NginxApply, sb.root, "app_example_com")
	if err != nil {
		t.Fatalf("nginx-apply: %v\n%s", err, out)
	}
	if sb.read("conf.d/app_example_com-upstream.conf") != "upstream v1\n" || sb.read("available/app_example_com.conf") != "site v1\n" {
		t.Fatal("nginx-apply did not install the files")
	}
	if target, err := os.Readlink(filepath.Join(sb.dir, "enabled/app_example_com.conf")); err != nil || target != filepath.Join(sb.dir, "available/app_example_com.conf") {
		t.Fatalf("site not enabled: %q, %v", target, err)
	}
	if log := sb.log(); !strings.Contains(log, "nginx -t\nsystemctl reload nginx\n") {
		t.Fatalf("log:\n%s", log)
	}

	// Only the upstream: the site file stays.
	if out, err := sb.run(bundle("upstream v2\n", ""), helper.NginxApply, sb.root, "app_example_com"); err != nil {
		t.Fatalf("upstream switch: %v\n%s", err, out)
	}
	if sb.read("conf.d/app_example_com-upstream.conf") != "upstream v2\n" || sb.read("available/app_example_com.conf") != "site v1\n" {
		t.Fatal("upstream switch changed the wrong files")
	}

	// nginx -t fails: every file is restored, and the files of the site are root's only.
	sb.write("nginx-fails", "")
	if out, err := sb.run(bundle("upstream bad\n", "site bad\n"), helper.NginxApply, sb.root, "app_example_com"); err == nil || !strings.Contains(out, "restored") {
		t.Fatalf("nginx-apply with a failing nginx -t = %v\n%s", err, out)
	}
	if sb.read("conf.d/app_example_com-upstream.conf") != "upstream v2\n" || sb.read("available/app_example_com.conf") != "site v1\n" {
		t.Fatal("a rejected configuration was not restored")
	}
	if _, err := os.Lstat(filepath.Join(sb.dir, "enabled/app_example_com.conf")); err != nil {
		t.Fatal("a rejected configuration removed an existing site link")
	}
	entries, _ := os.ReadDir(filepath.Join(sb.dir, "conf.d"))
	if len(entries) != 1 {
		t.Fatalf("leftover files in conf.d: %v", entries)
	}
}

func TestNginxApply_NewSiteRejected(t *testing.T) { forEachShell(t, testNginxApply_NewSiteRejected) }

func testNginxApply_NewSiteRejected(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("new_example_com", "new.example.com")
	sb.write("nginx-fails", "")
	if _, err := sb.run(bundle("u\n", "s\n"), helper.NginxApply, sb.root, "new_example_com"); err == nil {
		t.Fatal("nginx-apply succeeded although nginx -t failed")
	}
	for _, rel := range []string{"conf.d/new_example_com-upstream.conf", "available/new_example_com.conf", "enabled/new_example_com.conf"} {
		if _, err := os.Lstat(filepath.Join(sb.dir, rel)); err == nil {
			t.Errorf("%s was left behind", rel)
		}
	}
}

func TestNginxApply_BadInput(t *testing.T) { forEachShell(t, testNginxApply_BadInput) }

func testNginxApply_BadInput(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("app_example_com", "app.example.com")
	for name, stdin := range map[string]string{
		"no upstream":  bundle("", ""),
		"unknown kind": "upstream dQ==\nscript ZWNobw==\n",
		"bad base64":   "upstream !!!\n",
		"empty":        "",
	} {
		if out, err := sb.run(stdin, helper.NginxApply, sb.root, "app_example_com"); err == nil {
			t.Errorf("%s: nginx-apply succeeded:\n%s", name, out)
		}
	}
	if strings.Contains(sb.log(), "systemctl") {
		t.Fatal("bad input reloaded nginx")
	}
}

func TestNginxRemove(t *testing.T) { forEachShell(t, testNginxRemove) }

func testNginxRemove(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("app_example_com", "app.example.com")
	if _, err := sb.run(bundle("u\n", "s\n"), helper.NginxApply, sb.root, "app_example_com"); err != nil {
		t.Fatal(err)
	}
	sb.write("conf.d/other_com-upstream.conf", "other")
	if out, err := sb.run("", helper.NginxRemove, sb.root, "app_example_com"); err != nil {
		t.Fatalf("nginx-remove: %v\n%s", err, out)
	}
	entries, _ := os.ReadDir(filepath.Join(sb.dir, "conf.d"))
	if len(entries) != 1 || entries[0].Name() != "other_com-upstream.conf" {
		t.Fatalf("conf.d after nginx-remove: %v", entries)
	}
}

// H-04: paths are created one component at a time, never through a symlink, and only the
// final path is given to the container user.
func TestPreparePath(t *testing.T) { forEachShell(t, testPreparePath) }

func testPreparePath(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("app_example_com", "app.example.com")
	site := filepath.Join(sb.root, "app_example_com")

	if out, err := sb.run("", helper.PreparePath, sb.root, "app_example_com", "data/storage/framework/cache", "dir", "1337", "1000", "0775"); err != nil {
		t.Fatalf("prepare-path dir: %v\n%s", err, out)
	}
	if fi, err := os.Stat(filepath.Join(site, "data/storage/framework/cache")); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o775 {
		t.Fatalf("dir not created: %v, %v", fi, err)
	}
	if out, err := sb.run("", helper.PreparePath, sb.root, "app_example_com", "data/db/app.sqlite", "file", "1337", "1000", "0664"); err != nil {
		t.Fatalf("prepare-path file: %v\n%s", err, out)
	}
	if fi, err := os.Stat(filepath.Join(site, "data/db/app.sqlite")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("file not created: %v, %v", fi, err)
	}
	log := sb.log()
	if !strings.Contains(log, "chown -h 1337:1000 "+site+"/data/storage/framework/cache\n") || strings.Contains(log, "-R") {
		t.Fatalf("chown calls:\n%s", log)
	}

	outside := filepath.Join(sb.dir, "outside")
	mustMkdir(t, outside)
	if err := os.Symlink(outside, filepath.Join(site, "data/link")); err != nil {
		t.Fatal(err)
	}
	sb.write("deployments/app_example_com/data/plain", "")
	for name, args := range map[string][]string{
		"through a symlink":  {"data/link/x", "dir", "1", "1", "0755"},
		"the symlink itself": {"data/link", "dir", "1", "1", "0755"},
		"outside data":       {"shared/x", "dir", "1", "1", "0755"},
		"data itself":        {"data", "dir", "1", "1", "0755"},
		"parent reference":   {"data/../shared", "dir", "1", "1", "0755"},
		"absolute":           {"/etc/x", "dir", "1", "1", "0755"},
		"double slash":       {"data//x", "dir", "1", "1", "0755"},
		"negative owner":     {"data/x", "dir", "-1", "1", "0755"},
		"named owner":        {"data/x", "dir", "www", "1", "0755"},
		"bad mode":           {"data/x", "dir", "1", "1", "0999"},
		"bad kind":           {"data/x", "link", "1", "1", "0755"},
		"dir over a file":    {"data/plain/x", "dir", "1", "1", "0755"},
		"shell in the path":  {"data/$(id)", "dir", "1", "1", "0755"},
		"missing arguments":  {"data/x", "dir"},
	} {
		if out, err := sb.run("", append([]string{helper.PreparePath, sb.root, "app_example_com"}, args...)...); err == nil {
			t.Errorf("%s: prepare-path %q succeeded:\n%s", name, args, out)
		}
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("prepare-path wrote through a symlink: %v", entries)
	}
}

func TestCertificates(t *testing.T) { forEachShell(t, testCertificates) }

func testCertificates(t *testing.T, shell string) {
	sb := newSandbox(t, shell)
	sb.site("app_example_com", "app.example.com")
	if out, err := sb.run("", helper.CertInfo, sb.root, "app_example_com"); err != nil || out != "" {
		t.Fatalf("cert-info without a certificate = %q, %v", out, err)
	}
	sb.write("letsencrypt/live/app.example.com/fullchain.pem", "cert")
	out, err := sb.run("", helper.CertInfo, sb.root, "app_example_com")
	if err != nil || !strings.HasPrefix(out, "notAfter=") || !strings.Contains(sb.log(), "/live/app.example.com/fullchain.pem") {
		t.Fatalf("cert-info = %q, %v\n%s", out, err, sb.log())
	}
	if out, err := sb.run("", helper.CertDelete, sb.root, "app_example_com"); err != nil || !strings.Contains(sb.log(), "certbot delete --non-interactive --cert-name app.example.com\n") {
		t.Fatalf("cert-delete = %q, %v\n%s", out, err, sb.log())
	}

	// The domain comes from state.json and must be a plain host name.
	sb.site("evil_com", "../../etc")
	if _, err := sb.run("", helper.CertInfo, sb.root, "evil_com"); err == nil {
		t.Fatal("cert-info accepted a domain with ..")
	}
}
