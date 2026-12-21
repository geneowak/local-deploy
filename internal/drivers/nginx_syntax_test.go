//go:build nginx

package drivers_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
)

// nginxImages are the oldest and newest nginx versions local-deploy supports: Ubuntu 22.04
// ships 1.18 and Ubuntu 24.04 ships 1.24.
var nginxImages = []string{"nginx:1.18", "nginx:1.24", "nginx:stable"}

const nginxConf = `events {}
http {
    include /etc/nginx/conf.d/*.conf;
    include /etc/nginx/sites-enabled/*.conf;
}
`

// TestNginxSyntax renders every driver's templates in every variant, as one host serving
// all of them, and runs `nginx -t` on the result in each supported nginx version. It needs
// Docker: go test -tags=nginx -run TestNginxSyntax ./internal/drivers
func TestNginxSyntax(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("this test needs docker")
	}
	dir := t.TempDir()
	for _, sub := range []string{"conf.d", "sites-enabled", "letsencrypt/live", "local-deploy"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write(t, filepath.Join(dir, "nginx.conf"), nginxConf)
	// What init installs once per host: the shared map and the catch-all servers.
	write(t, filepath.Join(dir, "conf.d", "00-local-deploy.conf"), proxy.SharedConfig)
	writeCertificate(t, filepath.Join(dir, "local-deploy"), "local-deploy-default")
	if err := os.Rename(filepath.Join(dir, "local-deploy", "fullchain.pem"), filepath.Join(dir, "local-deploy", "default.crt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "local-deploy", "privkey.pem"), filepath.Join(dir, "local-deploy", "default.key")); err != nil {
		t.Fatal(err)
	}

	variants := []struct {
		name     string
		tls      bool
		aliases  []string
		redirect bool
	}{
		{name: "http"},
		{name: "http-aliases", aliases: []string{"www"}},
		{name: "tls", tls: true},
		{name: "tls-aliases", tls: true, aliases: []string{"www", "old"}},
		{name: "tls-redirect", tls: true, aliases: []string{"www"}, redirect: true},
	}
	port := 8080
	for _, d := range drivers.Builtin {
		for _, v := range variants {
			domain := d.Name + "-" + v.name + ".example.com"
			name := strings.ReplaceAll(domain, ".", "_")
			var aliases []string
			for _, a := range v.aliases {
				aliases = append(aliases, a+"."+domain)
			}
			files, err := proxy.Render(proxy.Site{
				Domain: domain, Name: name, Aliases: aliases, RedirectAliases: v.redirect,
				Port: port, ClientMaxBodySize: d.Defaults.ClientMaxBodySize, TLS: v.tls, Templates: d.Templates,
			})
			if err != nil {
				t.Fatalf("%s/%s: %v", d.Name, v.name, err)
			}
			port++
			write(t, filepath.Join(dir, "conf.d", name+"-upstream.conf"), files.Upstream)
			write(t, filepath.Join(dir, "sites-enabled", name+".conf"), files.Site)
			if v.tls {
				writeCertificate(t, filepath.Join(dir, "letsencrypt", "live", domain), domain)
			}
		}
	}

	for _, image := range nginxImages {
		t.Run(image, func(t *testing.T) {
			out, err := exec.CommandContext(t.Context(), "docker", "run", "--rm", "--network", "none",
				"-v", filepath.Join(dir, "nginx.conf")+":/etc/nginx/nginx.conf:ro",
				"-v", filepath.Join(dir, "conf.d")+":/etc/nginx/conf.d:ro",
				"-v", filepath.Join(dir, "sites-enabled")+":/etc/nginx/sites-enabled:ro",
				"-v", filepath.Join(dir, "letsencrypt")+":/etc/letsencrypt:ro",
				"-v", filepath.Join(dir, "local-deploy")+":/etc/nginx/local-deploy:ro",
				image, "nginx", "-t").CombinedOutput()
			if err != nil {
				t.Fatalf("nginx -t failed: %v\n%s", err, out)
			}
			// nginx >= 1.25.1 deprecates `listen ... http2`; the templates keep it because the
			// `http2 on;` replacement does not exist in 1.18 and 1.24.
			warnings := map[string]int{}
			for line := range strings.Lines(string(out)) {
				if _, msg, ok := strings.Cut(line, "nginx: [warn] "); ok {
					msg, _, _ = strings.Cut(msg, " in /etc/")
					warnings[strings.TrimSpace(msg)]++
				}
			}
			for msg, n := range warnings {
				t.Logf("warning ×%d: %s", n, msg)
			}
		})
	}
}

func write(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeCertificate writes a self-signed certificate where Certbot would put the real one.
func writeCertificate(t *testing.T, dir, domain string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: domain},
		DNSNames:     []string{domain, "*." + domain},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, "fullchain.pem"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})))
	write(t, filepath.Join(dir, "privkey.pem"), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})))
}
