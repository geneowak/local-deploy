//go:build nginx

package helper_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/helper"
)

// rootScript runs as root in a Debian nginx container against the installed helper, with
// the real nginx -t, chown and dash; only systemctl is a stub.
var rootScript = `set -eu
fail() { echo "FAIL: $*"; exit 1; }
H=/usr/local/libexec/local-deploy/helper R=/opt/deployments S=app_example_com
b64() { printf '%s' "$1" | base64 -w0; }

up='upstream app_example_com_backend { server 127.0.0.1:8080; }'
site='server { listen 80; server_name app.example.com; location / { proxy_pass http://app_example_com_backend; } }'
printf 'upstream %s\nsite %s\n' "$(b64 "$up")" "$(b64 "$site")" | $H nginx-apply $R $S
[ -L /etc/nginx/sites-enabled/$S.conf ] || fail "site not enabled"
[ "$(stat -c %U:%a /etc/nginx/conf.d/$S-upstream.conf)" = root:644 ] || fail "upstream file owner or mode"

if printf 'upstream %s\n' "$(b64 'upstream broken {')" | $H nginx-apply $R $S 2>/dev/null; then fail "broken config accepted"; fi
grep -q 8080 /etc/nginx/conf.d/$S-upstream.conf || fail "broken config not restored"
nginx -t 2>/dev/null || fail "nginx config broken after the restore"

$H prepare-path $R $S data/storage/logs dir 1337 1000 0775
[ "$(stat -c %u:%g:%a $R/$S/data/storage/logs)" = 1337:1000:775 ] || fail "prepare-path owner"
[ "$(stat -c %u $R/$S/data/storage)" = 0 ] || fail "parent directory not root-owned"
ln -s /etc $R/$S/data/etc
if $H prepare-path $R $S data/etc/local-deploy-x dir 1337 1000 0775 2>/dev/null; then fail "followed a symlink"; fi
[ ! -e /etc/local-deploy-x ] || fail "created a directory through a symlink"
if $H nginx-remove /opt $S 2>/dev/null; then fail "accepted an unlisted root"; fi

$H nginx-remove $R $S
[ ! -e /etc/nginx/conf.d/$S-upstream.conf ] && [ ! -e /etc/nginx/sites-enabled/$S.conf ] || fail "site files not removed"
[ "$($H version)" = "` + helper.ProtocolString + `" ] || fail "version"
echo HELPER-ROOT-OK
`

// setupScript installs the helper as init does and prepares one site.
const setupScript = `set -eu
install -D -m 0755 /src/helper.sh /usr/local/libexec/local-deploy/helper
printf '#!/bin/sh\nexit 0\n' > /usr/local/bin/systemctl && chmod 0755 /usr/local/bin/systemctl
mkdir -p /etc/local-deploy /etc/nginx/sites-available /etc/nginx/sites-enabled /opt/deployments/app_example_com/data
echo /opt/deployments > /etc/local-deploy/deploy-paths
printf '{\n  "schema_version": 1,\n  "domain": "app.example.com",\n  "app_type": "spa"\n}\n' > /opt/deployments/app_example_com/state.json
printf 'events {}\nhttp {\n  include /etc/nginx/conf.d/*.conf;\n  include /etc/nginx/sites-enabled/*.conf;\n}\n' > /etc/nginx/nginx.conf
rm -f /etc/nginx/conf.d/default.conf
`

// TestHelperAsRoot runs the helper as root with a real nginx, on the oldest and newest
// supported nginx. It needs Docker: go test -tags=nginx -run TestHelperAsRoot ./internal/helper
func TestHelperAsRoot(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("this test needs docker")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "helper.sh"), []byte(helper.Script), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, image := range []string{"nginx:1.18", "nginx:stable"} {
		t.Run(image, func(t *testing.T) {
			out, err := exec.Command("docker", "run", "--rm", "-v", dir+":/src:ro", image,
				"sh", "-c", setupScript+rootScript).CombinedOutput()
			if err != nil || !strings.Contains(string(out), "HELPER-ROOT-OK") {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}
