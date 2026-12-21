package proxy_test

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/geneowak/local-deploy/internal/proxy"
)

var templates = fstest.MapFS{
	"upstream.conf.tmpl":  {Data: []byte("upstream {{.SanitizedDomain}}-backend { server 127.0.0.1:{{.ActivePort}}; }\n")},
	"site_http.conf.tmpl": {Data: []byte("http names={{.ServerNames}} aliases={{.AliasServerNames}} redirect={{.RedirectAliases}} body={{.ClientMaxBodySize}}\n")},
	"site_ssl.conf.tmpl":  {Data: []byte("https {{.Domain}} {{range .DomainAliases}}[{{.}}]{{end}}\n")},
}

func testSite() proxy.Site {
	return proxy.Site{
		Domain: "example.com", Name: "example_com", Aliases: []string{"www.example.com"}, RedirectAliases: true,
		Port: 8081, ClientMaxBodySize: "20m", Templates: templates, StagingDir: "/opt/deployments/example_com/.nginx",
	}
}

func TestRender(t *testing.T) {
	site := testSite()
	files, err := proxy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	if files.Upstream != "upstream example_com-backend { server 127.0.0.1:8081; }\n" {
		t.Errorf("upstream = %q", files.Upstream)
	}
	if files.Site != "http names=example.com aliases=www.example.com redirect=true body=20m\n" {
		t.Errorf("site = %q", files.Site)
	}

	site.RedirectAliases = false
	files, _ = proxy.Render(site)
	if !strings.Contains(files.Site, "names=example.com www.example.com ") {
		t.Errorf("aliases served directly should join server_name: %q", files.Site)
	}

	site.TLS = true
	files, _ = proxy.Render(site)
	if files.Site != "https example.com [www.example.com]\n" {
		t.Errorf("TLS site = %q", files.Site)
	}
}

func TestRender_Errors(t *testing.T) {
	cases := map[string]fs.FS{
		"nil templates":     nil,
		"missing template":  fstest.MapFS{"upstream.conf.tmpl": templates["upstream.conf.tmpl"]},
		"unknown field":     withFile("site_http.conf.tmpl", "{{.Nope}}"),
		"bad syntax":        withFile("site_http.conf.tmpl", "{{if}}"),
		"missing ssl (TLS)": fstest.MapFS{"upstream.conf.tmpl": templates["upstream.conf.tmpl"], "site_http.conf.tmpl": templates["site_http.conf.tmpl"]},
	}
	for name, fsys := range cases {
		site := testSite()
		site.Templates = fsys
		if err := proxy.ValidateTemplates(site); err == nil {
			t.Errorf("%s: ValidateTemplates succeeded", name)
		}
	}
	if err := proxy.ValidateTemplates(testSite()); err != nil {
		t.Fatalf("valid templates: %v", err)
	}
}

func withFile(name, content string) fstest.MapFS {
	m := fstest.MapFS{}
	maps.Copy(m, templates)
	m[name] = &fstest.MapFile{Data: []byte(content)}
	return m
}

func TestWithOverrides(t *testing.T) {
	overrides := fstest.MapFS{"site_http.conf.tmpl": {Data: []byte("custom {{.Domain}}:{{.ActivePort}}\n")}}
	site := testSite()
	site.Templates = proxy.WithOverrides(templates, overrides)
	files, err := proxy.Render(site)
	if err != nil {
		t.Fatal(err)
	}
	if files.Site != "custom example.com:8081\n" || !strings.HasPrefix(files.Upstream, "upstream example_com-backend") {
		t.Fatalf("overlay: %+v", files)
	}
	if proxy.WithOverrides(templates, nil) == nil {
		t.Fatal("nil overrides must return base")
	}
	broken := proxy.WithOverrides(templates, errFS{})
	if _, err := broken.Open("upstream.conf.tmpl"); err == nil {
		t.Fatal("errors other than not-exist must not fall through to base")
	}
}

type errFS struct{}

func (errFS) Open(string) (fs.File, error) { return nil, fs.ErrPermission }

// fakeHost records commands and staged files.
type fakeHost struct {
	runs, sudos []string
	written     map[string]string
	runOut      map[string]string
	sudoOut     string
	sudoErr     error
}

func newFakeHost() *fakeHost {
	return &fakeHost{written: map[string]string{}, runOut: map[string]string{}}
}

func (h *fakeHost) Run(_ context.Context, cmd string) (string, error) {
	h.runs = append(h.runs, cmd)
	for sub, out := range h.runOut {
		if strings.Contains(cmd, sub) {
			return out, nil
		}
	}
	return "", nil
}

func (h *fakeHost) RunSudo(_ context.Context, cmd string) (string, error) {
	h.sudos = append(h.sudos, cmd)
	return h.sudoOut, h.sudoErr
}

func (h *fakeHost) WriteFile(_ context.Context, name string, data []byte, perm fs.FileMode) error {
	if perm != 0o644 {
		return errors.New("unexpected mode")
	}
	h.written[name] = string(data)
	return nil
}

func TestNginx_ApplySite(t *testing.T) {
	host := newFakeHost()
	if err := proxy.NewNginx(host).ApplySite(t.Context(), testSite()); err != nil {
		t.Fatal(err)
	}
	// H-09: content travels via WriteFile (stdin), never inside the sudo command line.
	if len(host.written) != 2 || !strings.Contains(host.written["/opt/deployments/example_com/.nginx/site.conf"], "names=example.com") {
		t.Fatalf("staged files = %v", host.written)
	}
	script := host.sudos[0]
	for _, want := range []string{
		"install -m 0644 -o root -g root '/opt/deployments/example_com/.nginx/upstream.conf' '/etc/nginx/conf.d/example_com-upstream.conf'",
		"install -m 0644 -o root -g root '/opt/deployments/example_com/.nginx/site.conf' '/etc/nginx/sites-available/example_com.conf'",
		"ln -sfn '/etc/nginx/sites-available/example_com.conf' '/etc/nginx/sites-enabled/example_com.conf'",
		"if ! nginx -t; then if [ -f '/etc/nginx/conf.d/example_com-upstream.conf.local-deploy.bak' ]; then mv -f",
		"systemctl reload nginx",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("apply script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "names=example.com") {
		t.Fatal("file content leaked into the sudo command")
	}
}

func TestNginx_SwitchUpstream(t *testing.T) {
	host := newFakeHost()
	if err := proxy.NewNginx(host).SwitchUpstream(t.Context(), testSite()); err != nil {
		t.Fatal(err)
	}
	if len(host.written) != 1 || strings.Contains(host.sudos[0], "ln -sfn") || strings.Contains(host.sudos[0], "sites-available") {
		t.Fatalf("SwitchUpstream must only touch the upstream: %v\n%s", host.written, host.sudos[0])
	}
}

func TestNginx_EnableTLS(t *testing.T) {
	host := newFakeHost()
	if err := proxy.NewNginx(host).EnableTLS(t.Context(), testSite(), "ops@example.com"); err != nil {
		t.Fatal(err)
	}
	want := "certbot certonly --nginx --non-interactive --agree-tos --keep-until-expiring --expand --email 'ops@example.com' -d 'example.com' -d 'www.example.com'"
	if host.sudos[0] != want {
		t.Fatalf("certbot = %q", host.sudos[0])
	}
	if !strings.HasPrefix(host.written["/opt/deployments/example_com/.nginx/site.conf"], "https example.com") {
		t.Fatalf("TLS site not applied: %v", host.written)
	}
}

func TestNginx_StatusRemoveAndDelete(t *testing.T) {
	host := newFakeHost()
	host.runOut["systemctl is-active nginx"] = "active\n"
	host.runOut["sites-enabled"] = "present\n"
	host.sudoOut = "notAfter=Feb 11 23:59:59 2027 GMT\n"
	ng := proxy.NewNginx(host)

	st, err := ng.Status(t.Context(), "example.com", "example_com")
	if err != nil {
		t.Fatal(err)
	}
	if !st.ServiceActive || !st.SiteConfigured || !st.CertExists || st.CertExpiresAt.Year() != 2027 {
		t.Fatalf("Status = %+v", st)
	}

	host.sudoOut = ""
	host.runOut = map[string]string{}
	if st, _ := ng.Status(t.Context(), "example.com", "example_com"); st.ServiceActive || st.SiteConfigured || st.CertExists {
		t.Fatalf("empty Status = %+v", st)
	}

	if err := ng.RemoveSite(t.Context(), "example_com"); err != nil {
		t.Fatal(err)
	}
	if err := ng.DeleteCertificate(t.Context(), "example.com"); err != nil {
		t.Fatal(err)
	}
	if err := ng.Install(t.Context()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(host.sudos, "\n")
	for _, want := range []string{"rm -f '/etc/nginx/sites-enabled/example_com.conf'", "certbot delete --non-interactive --cert-name 'example.com'", "apt-get install",
		"> /etc/nginx/conf.d/00-local-deploy.conf", "$local_deploy_connection_upgrade", "return 444", "-out /etc/nginx/local-deploy/default.crt"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestNginx_Errors(t *testing.T) {
	host := newFakeHost()
	host.sudoErr = errors.New("nginx: [emerg] unknown directive")
	ng := proxy.NewNginx(host)
	site := testSite()
	checks := map[string]error{
		"ApplySite":         ng.ApplySite(t.Context(), site),
		"SwitchUpstream":    ng.SwitchUpstream(t.Context(), site),
		"EnableTLS":         ng.EnableTLS(t.Context(), site, "a@b.c"),
		"RemoveSite":        ng.RemoveSite(t.Context(), "example_com"),
		"DeleteCertificate": ng.DeleteCertificate(t.Context(), "example.com"),
		"Install":           ng.Install(t.Context()),
	}
	for name, err := range checks {
		if err == nil {
			t.Errorf("%s succeeded despite a sudo failure", name)
		}
	}
	site.StagingDir = ""
	if err := proxy.NewNginx(newFakeHost()).ApplySite(t.Context(), site); err == nil {
		t.Fatal("ApplySite without a staging directory succeeded")
	}
}
