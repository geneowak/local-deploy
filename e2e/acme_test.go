//go:build e2e

package e2e_test

import (
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// pebble is the test CA of the Let's Encrypt project. It issues certificates over the same
// protocol, after the same check of port 80, but only its own test root trusts them.
const pebble = "ghcr.io/letsencrypt/pebble@sha256:0c81f05db371f436c97fb894bd6d2ab8fc9c8e2ce40f8bef8a8e15941bcd75ef"

const pebbleConfig = `{"pebble": {
  "listenAddress": "127.0.0.1:14000", "managementListenAddress": "127.0.0.1:15000",
  "certificate": "test/certs/localhost/cert.pem", "privateKey": "test/certs/localhost/key.pem",
  "httpPort": 80, "tlsPort": 443
}}`

// startCA runs a test CA on the host, which finds the domains on the host itself, and makes
// certbot use it instead of Let's Encrypt. By default this CA rejects 5% of valid nonces on
// purpose, which certbot does not always survive. The caller must call stop.
func (h hostCheck) startCA(t *testing.T, domains ...string) (stop func()) {
	t.Helper()
	hosts := ""
	for _, d := range domains {
		hosts += " --add-host " + d + ":127.0.0.1"
	}
	h.run(t, "cat > /tmp/pebble.json <<'EOF'\n"+pebbleConfig+"\nEOF")
	h.run(t, "docker run -d --name e2e-pebble --network host -e PEBBLE_VA_NOSLEEP=1 -e PEBBLE_WFE_NONCEREJECT=0 -v /tmp/pebble.json:/pebble.json:ro"+hosts+" "+pebble+" -config /pebble.json")
	h.sudo(t, "printf 'server = https://127.0.0.1:14000/dir\\nno-verify-ssl = True\\n' >> /etc/letsencrypt/cli.ini")
	stop = func() { _, _ = h.exec(t, "docker rm -f e2e-pebble") }
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(500 * time.Millisecond) {
		if _, err := h.exec(t, "curl -skf https://127.0.0.1:14000/dir"); err == nil {
			return stop
		}
		if time.Now().After(deadline) {
			out, _ := h.exec(t, "docker logs e2e-pebble 2>&1 | tail -20")
			stop()
			t.Fatalf("the test CA did not start:\n%s", out)
		}
	}
}

// servedCert returns the certificate that nginx presents for the site.
func (h hostCheck) servedCert(t *testing.T) *x509.Certificate {
	t.Helper()
	out := h.run(t, fmt.Sprintf("openssl s_client -connect 127.0.0.1:443 -servername %s </dev/null 2>/dev/null | openssl x509", h.domain))
	block, _ := pem.Decode([]byte(out))
	if block == nil {
		t.Fatalf("no certificate in %q", out)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

// certifies checks that nginx serves a certificate for exactly these domains, that it is
// the site's only one, and that plain HTTP redirects to HTTPS.
func (h hostCheck) certifies(t *testing.T, domains ...string) {
	t.Helper()
	h.await(t, func(string, int) bool {
		served := h.servedCert(t).DNSNames
		slices.Sort(served)
		return slices.Equal(served, slices.Sorted(slices.Values(domains)))
	}, "a certificate for "+strings.Join(domains, ", "))
	if live := strings.Fields(h.sudo(t, "ls /etc/letsencrypt/live")); !slices.Equal(live, []string{"README", h.domain}) {
		t.Fatalf("certificates on the host: %q, want one for %s", live, h.domain)
	}
	if out := h.run(t, h.curl()+" -o /dev/null -w '%{http_code} %{redirect_url}' http://"+h.domain+"/"); out != "301 https://"+h.domain+"/" {
		t.Fatalf("plain HTTP answers %q", out)
	}
}
