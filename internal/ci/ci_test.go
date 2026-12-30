package ci_test

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v3"

	"github.com/geneowak/local-deploy/internal/ci"
)

var update = flag.Bool("update", false, "rewrite the golden files in testdata")

var created = time.Date(2026, 12, 22, 23, 30, 0, 0, time.FixedZone("UTC+2", 2*3600))

func TestNewKey(t *testing.T) {
	priv, line, err := ci.NewKey("example.com", created, 8080, 8081)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.ParsePrivateKey(priv)
	if err != nil {
		t.Fatalf("private key: %v", err)
	}
	pub, comment, opts, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatalf("authorized_keys line %q: %v", line, err)
	}
	if string(pub.Marshal()) != string(signer.PublicKey().Marshal()) {
		t.Fatal("the line is not for the private key")
	}
	// The date is UTC's: 21:30 on the 22nd.
	wantOpts := []string{"restrict", "port-forwarding", `permitopen="127.0.0.1:8080"`, `permitopen="127.0.0.1:8081"`}
	if comment != "local-deploy-ci:example.com:2026-12-22" || !slices.Equal(opts, wantOpts) {
		t.Fatalf("comment %q, options %q", comment, opts)
	}
}

func TestInstalledAndRemove(t *testing.T) {
	_, ours1, _ := ci.NewKey("example.com", created, 8080, 8081)
	_, ours2, _ := ci.NewKey("example.com", created.AddDate(0, 1, 0), 8080, 8081)
	_, sub, _ := ci.NewKey("api.example.com", created, 8082, 8083)
	_, lookalike, _ := ci.NewKey("example.com.au", created, 8084, 8085)
	_, personal, _ := ci.NewKey("x", created)
	personal = strings.Replace(personal, "local-deploy-ci:x:2026-12-22", "alice@laptop", 1)
	content := strings.Join([]string{"# keys", personal, ours1, sub, "not a key", lookalike, ours2, ""}, "\n")

	keys := ci.Installed([]byte(content), "example.com")
	if len(keys) != 2 || keys[0].Date != "2026-12-22" || keys[1].Date != "2027-01-22" || !strings.HasPrefix(keys[0].Fingerprint, "SHA256:") {
		t.Fatalf("Installed = %+v", keys)
	}

	rest, removed := ci.Remove([]byte(content), "example.com", func(k ci.Key) bool { return k.Date == "2026-12-22" })
	want := strings.Join([]string{"# keys", personal, sub, "not a key", lookalike, ours2, ""}, "\n")
	if len(removed) != 1 || string(rest) != want {
		t.Fatalf("Remove by date: removed %+v, rest:\n%s", removed, rest)
	}
	rest, removed = ci.Remove([]byte(content), "example.com", func(ci.Key) bool { return true })
	want = strings.Join([]string{"# keys", personal, sub, "not a key", lookalike, ""}, "\n")
	if len(removed) != 2 || string(rest) != want {
		t.Fatalf("Remove all: removed %+v, rest:\n%s", removed, rest)
	}
}

func TestSecrets(t *testing.T) {
	setup := ci.Setup{Provider: ci.GitHub, Scope: ci.ScopeRepository, Env: "eu-west", Config: "C", Key: []byte("K"), KnownHosts: "H", SudoPassword: "P"}
	var names []string
	for _, s := range setup.Secrets() {
		names = append(names, s.Name+"="+s.Value)
	}
	want := []string{"DEPLOY_CONFIG_EU_WEST=C", "DEPLOY_SSH_KEY_EU_WEST=K", "DEPLOY_SSH_KNOWN_HOSTS_EU_WEST=H", "DEPLOY_SUDO_PASSWORD_EU_WEST=P"}
	if !slices.Equal(names, want) {
		t.Fatalf("repository scope: %q", names)
	}
	if c := setup.SetCommand(setup.KeySecret()).String(); c != "gh secret set DEPLOY_SSH_KEY_EU_WEST" {
		t.Fatalf("command %q", c)
	}

	setup.Scope, setup.SudoPassword = ci.ScopeEnvironment, ""
	if s := setup.Secrets(); len(s) != 3 || s[1].Name != "DEPLOY_SSH_KEY" {
		t.Fatalf("environment scope, no sudo password: %+v", s)
	}
	if c := setup.SetCommand(setup.KeySecret()).String(); c != "gh secret set DEPLOY_SSH_KEY --env eu-west" {
		t.Fatalf("command %q", c)
	}
	if _, ok := setup.UpdateCommand(setup.KeySecret()); ok {
		t.Fatal("gh secret set replaces secrets; no update command expected")
	}

	setup.Provider, setup.SudoPassword = ci.GitLab, "P"
	var cmds []string
	for _, s := range setup.Secrets() {
		cmds = append(cmds, setup.SetCommand(s).String())
	}
	wantCmds := []string{
		"glab variable set DEPLOY_CONFIG --scope eu-west --protected --raw --type file",
		"glab variable set DEPLOY_SSH_KEY_FILE --scope eu-west --protected --raw --type file",
		"glab variable set DEPLOY_SSH_KNOWN_HOSTS_FILE --scope eu-west --protected --raw --type file",
		"glab variable set DEPLOY_SUDO_PASSWORD --scope eu-west --protected --raw --masked",
	}
	if !slices.Equal(cmds, wantCmds) {
		t.Fatalf("GitLab commands:\n%s", strings.Join(cmds, "\n"))
	}
	if c, ok := setup.UpdateCommand(setup.KeySecret()); !ok || c.String() != "glab variable update DEPLOY_SSH_KEY_FILE --scope eu-west --protected --raw --type file" {
		t.Fatalf("GitLab update: %q", c)
	}
}

func TestWorkflow_Golden(t *testing.T) {
	const release = "0123456789abcdef0123456789abcdef01234567 # v0.1.0"
	for name, w := range map[string]ci.Workflow{
		"github-environment":         {Provider: ci.GitHub, Scope: ci.ScopeEnvironment, Env: "production", Version: "v0.1.0", ActionRef: release},
		"github-repository-sudo-arm": {Provider: ci.GitHub, Scope: ci.ScopeRepository, Env: "staging", Version: "v0.1.0", ActionRef: release, ARM64: true, Sudo: true},
		"gitlab":                     {Provider: ci.GitLab, Env: "production", Version: "v0.1.0", ActionRef: "v0.1.0", Sudo: true},
		"gitlab-staging":             {Provider: ci.GitLab, Env: "staging", Version: "v0.1.0", ActionRef: "v0.1.0"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := w.Render()
			if err != nil {
				t.Fatal(err)
			}
			var doc map[string]any
			if err := yaml.Unmarshal(got, &doc); err != nil {
				t.Fatalf("not YAML: %v\n%s", err, got)
			}
			golden := filepath.Join("testdata", name+".yml")
			if *update {
				if err := os.WriteFile(golden, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(golden)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("%s differs (run go test -update and review the diff):\n%s", golden, got)
			}
		})
	}
	if p := (ci.Workflow{Provider: ci.GitHub, Env: "production"}).Path(); p != ".github/workflows/deploy-production.yml" {
		t.Fatalf("GitHub path %s", p)
	}
	if p := (ci.Workflow{Provider: ci.GitLab, Env: "production"}).Path(); p != ".gitlab/deploy-production.yml" {
		t.Fatalf("GitLab path %s", p)
	}
}
