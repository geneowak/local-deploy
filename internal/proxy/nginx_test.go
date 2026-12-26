package proxy_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/geneowak/local-deploy/internal/helper"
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
		Port: 8081, ClientMaxBodySize: "20m", Templates: templates, Root: "/opt/deployments",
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

// fakeHost records commands and helper actions.
type fakeHost struct {
	runs, sudos []string
	actions     []action
	runOut      map[string]string
	privOut     string
	err         error // RunSudo and Privileged fail with it
}

type action struct {
	name  string
	args  []string
	stdin string
}

func newFakeHost() *fakeHost {
	return &fakeHost{runOut: map[string]string{}}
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
	return "", h.err
}

func (h *fakeHost) Privileged(_ context.Context, name string, args []string, stdin []byte) (string, error) {
	h.actions = append(h.actions, action{name, args, string(stdin)})
	return h.privOut, h.err
}

// files decodes an nginx-apply input.
func files(t *testing.T, stdin string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for line := range strings.Lines(stdin) {
		kind, data, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		out[kind] = string(raw)
	}
	return out
}

var siteArgs = []string{"/opt/deployments", "example_com"}

func TestNginx_ApplySite(t *testing.T) {
	host := newFakeHost()
	if err := proxy.NewNginx(host).ApplySite(t.Context(), testSite()); err != nil {
		t.Fatal(err)
	}
	a := host.actions[0]
	if a.name != helper.NginxApply || !slices.Equal(a.args, siteArgs) {
		t.Fatalf("action %+v", a)
	}
	// Content travels on stdin, never in a command line.
	got := files(t, a.stdin)
	if !strings.HasPrefix(got["upstream"], "upstream example_com-backend") || !strings.Contains(got["site"], "names=example.com") {
		t.Fatalf("files sent: %v", got)
	}
}

func TestNginx_SwitchUpstream(t *testing.T) {
	host := newFakeHost()
	if err := proxy.NewNginx(host).SwitchUpstream(t.Context(), testSite()); err != nil {
		t.Fatal(err)
	}
	if got := files(t, host.actions[0].stdin); len(got) != 1 || got["upstream"] == "" {
		t.Fatalf("SwitchUpstream must only send the upstream: %v", got)
	}
}

func TestNginx_EnableTLS(t *testing.T) {
	host := newFakeHost()
	if err := proxy.NewNginx(host).EnableTLS(t.Context(), testSite(), "ops@example.com"); err != nil {
		t.Fatal(err)
	}
	want := "certbot certonly --webroot -w /var/www/html --non-interactive --agree-tos --keep-until-expiring --deploy-hook 'systemctl reload nginx' --cert-name 'example.com' --renew-with-new-domains --email 'ops@example.com' -d 'example.com' -d 'www.example.com'"
	if host.sudos[0] != want {
		t.Fatalf("certbot = %q", host.sudos[0])
	}
	if err := proxy.NewNginx(host).EnableTLS(t.Context(), testSite(), ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(host.sudos[1], " --register-unsafely-without-email -d 'example.com'") {
		t.Fatalf("certbot without an email = %q", host.sudos[1])
	}
	if got := files(t, host.actions[0].stdin); !strings.HasPrefix(got["site"], "https example.com") {
		t.Fatalf("TLS site not applied: %v", got)
	}
}

func TestNginx_StatusRemoveAndDelete(t *testing.T) {
	host := newFakeHost()
	host.runOut["systemctl is-active nginx"] = "active\n"
	host.runOut["sites-enabled"] = "present\n"
	host.runOut["cat '/etc/nginx/conf.d/example_com-upstream.conf'"] = "upstream example_com-backend {\n    server 127.0.0.1:8081;\n}\n"
	host.privOut = "notAfter=Feb 11 23:59:59 2027 GMT\n"
	ng := proxy.NewNginx(host)

	st, err := ng.Status(t.Context(), testSite())
	if err != nil {
		t.Fatal(err)
	}
	if !st.ServiceActive || !st.SiteConfigured || !st.CertExists || st.CertExpiresAt.Year() != 2027 || st.UpstreamPort != 8081 {
		t.Fatalf("Status = %+v", st)
	}
	if a := host.actions[0]; a.name != helper.CertInfo || !slices.Equal(a.args, siteArgs) {
		t.Fatalf("certificate read with %+v", a)
	}

	host.privOut = ""
	host.runOut = map[string]string{}
	if st, _ := ng.Status(t.Context(), testSite()); st.ServiceActive || st.SiteConfigured || st.CertExists || st.UpstreamPort != 0 {
		t.Fatalf("empty Status = %+v", st)
	}
	// Before init the helper refuses the site: there is no certificate either.
	host.err = errors.New("not a local-deploy site")
	if st, err := ng.Status(t.Context(), testSite()); err != nil || st.CertExists {
		t.Fatalf("Status before init = %+v, %v", st, err)
	}
	host.err = nil

	host.actions = nil
	if err := ng.RemoveSite(t.Context(), testSite()); err != nil {
		t.Fatal(err)
	}
	if err := ng.DeleteCertificate(t.Context(), testSite()); err != nil {
		t.Fatal(err)
	}
	if len(host.actions) != 2 || host.actions[0].name != helper.NginxRemove || host.actions[1].name != helper.CertDelete || !slices.Equal(host.actions[1].args, siteArgs) {
		t.Fatalf("actions %+v", host.actions)
	}
	if err := ng.Install(t.Context()); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(host.sudos, "\n")
	for _, want := range []string{"install -y -qq nginx certbot openssl",
		"> /etc/nginx/conf.d/00-local-deploy.conf", "$local_deploy_connection_upgrade", "return 444", "-out /etc/nginx/local-deploy/default.crt"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in:\n%s", want, joined)
		}
	}
}

func TestNginx_Errors(t *testing.T) {
	host := newFakeHost()
	host.err = errors.New("nginx: [emerg] unknown directive")
	ng := proxy.NewNginx(host)
	site := testSite()
	checks := map[string]error{
		"ApplySite":         ng.ApplySite(t.Context(), site),
		"SwitchUpstream":    ng.SwitchUpstream(t.Context(), site),
		"EnableTLS":         ng.EnableTLS(t.Context(), site, "a@b.c"),
		"RemoveSite":        ng.RemoveSite(t.Context(), site),
		"DeleteCertificate": ng.DeleteCertificate(t.Context(), site),
		"Install":           ng.Install(t.Context()),
	}
	for name, err := range checks {
		if err == nil {
			t.Errorf("%s succeeded despite a host failure", name)
		}
	}
	site.Root = ""
	if err := proxy.NewNginx(newFakeHost()).ApplySite(t.Context(), site); err == nil {
		t.Fatal("ApplySite without a deploy path succeeded")
	}
}
