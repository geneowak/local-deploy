package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSSHConfig(t *testing.T, content string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestApplySSHConfig(t *testing.T) {
	keys := t.TempDir()
	key := filepath.Join(keys, "prod_ed25519")
	if err := os.WriteFile(key, []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	file := writeSSHConfig(t, `
Host prod
  HostName 203.0.113.5
  Port 2222
  IdentityFile `+filepath.Join(keys, "missing")+`
  IdentityFile `+filepath.Join(keys, "%h_ed25519")+`
  ProxyJump ops@bastion

Host bastion
  HostName 198.51.100.7
  Port 2200
  User ignored-because-the-hop-names-one

Host via-alias
  ProxyJump bastion

Host direct
  ProxyJump none

Host piped
  ProxyCommand ssh -W %h:%p bastion

Host chained
  ProxyJump a,b

Host double
  ProxyJump double-bastion

Host double-bastion
  ProxyJump bastion

Host *
  User someone
`)

	for _, tc := range []struct {
		name    string
		cfg     Config
		want    Config
		wantErr string
	}{
		{name: "alias", cfg: Config{Host: "prod", User: "deploy", Port: 22},
			want: Config{Host: "prod", User: "deploy", HostName: "203.0.113.5", Port: 2222, SSHKeyFile: key,
				Jump: &JumpHost{Host: "198.51.100.7", Port: 2200, User: "ops"}}},
		{name: "DEPLOY_* values win", cfg: Config{Host: "prod", User: "deploy", Port: 22, portSet: true, SSHKeyFile: "/keys/mine"},
			want: Config{Host: "prod", User: "deploy", HostName: "203.0.113.5", Port: 22, SSHKeyFile: "/keys/mine",
				Jump: &JumpHost{Host: "198.51.100.7", Port: 2200, User: "ops"}}},
		{name: "a key in DEPLOY_SSH_KEY wins", cfg: Config{Host: "prod", User: "deploy", Port: 22, SSHKey: "PEM"},
			want: Config{Host: "prod", User: "deploy", HostName: "203.0.113.5", Port: 2222, SSHKey: "PEM",
				Jump: &JumpHost{Host: "198.51.100.7", Port: 2200, User: "ops"}}},
		{name: "the jump host's user comes from its entry", cfg: Config{Host: "via-alias", User: "deploy", Port: 22},
			want: Config{Host: "via-alias", User: "deploy", Port: 22,
				Jump: &JumpHost{Host: "198.51.100.7", Port: 2200, User: "ignored-because-the-hop-names-one"}}},
		{name: "ProxyJump none", cfg: Config{Host: "direct", User: "deploy", Port: 22},
			want: Config{Host: "direct", User: "deploy", Port: 22}},
		{name: "not in the file", cfg: Config{Host: "203.0.113.9", User: "deploy", Port: 22},
			want: Config{Host: "203.0.113.9", User: "deploy", Port: 22}},
		{name: "ProxyCommand", cfg: Config{Host: "piped", User: "deploy"}, wantErr: "ProxyCommand"},
		{name: "several hops", cfg: Config{Host: "chained", User: "deploy"}, wantErr: "several hops"},
		{name: "a jump host that jumps", cfg: Config{Host: "double", User: "deploy"}, wantErr: "one hop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg
			warning, err := applySSHConfig(&cfg, file)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || warning != "" {
				t.Fatalf("applySSHConfig = %q, %v", warning, err)
			}
			if cfg.Host != tc.want.Host || cfg.HostName != tc.want.HostName || cfg.Port != tc.want.Port || cfg.User != tc.want.User ||
				cfg.SSHKeyFile != tc.want.SSHKeyFile || cfg.SSHKey != tc.want.SSHKey || !sameJump(cfg.Jump, tc.want.Jump) {
				t.Fatalf("got  %+v (jump %+v)\nwant %+v (jump %+v)", cfg, cfg.Jump, tc.want, tc.want.Jump)
			}
		})
	}
}

func sameJump(a, b *JumpHost) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func TestApplySSHConfig_UnreadableFileIsSkipped(t *testing.T) {
	for name, file := range map[string]string{
		"missing":     filepath.Join(t.TempDir(), "none"),
		"no file":     "",
		"unsupported": writeSSHConfig(t, "Match exec \"true\"\n  Port 9\nHost prod\n  Port 2222\n"),
	} {
		cfg := Config{Host: "prod", User: "deploy", Port: 22}
		warning, err := applySSHConfig(&cfg, file)
		if err != nil || cfg.Port != 22 || (name == "unsupported") != strings.Contains(warning, "cannot read") {
			t.Errorf("%s: port %d, warning %q, err %v", name, cfg.Port, warning, err)
		}
	}
}

func TestParseJump(t *testing.T) {
	for in, want := range map[string]JumpHost{
		"bastion":                  {Host: "bastion"},
		"ops@bastion":              {Host: "bastion", User: "ops"},
		"ops@bastion:2200":         {Host: "bastion", Port: 2200, User: "ops"},
		"ssh://ops@198.51.100.7:9": {Host: "198.51.100.7", Port: 9, User: "ops"},
		"[2001:db8::1]:2200":       {Host: "2001:db8::1", Port: 2200},
	} {
		if got, err := parseJump(in); err != nil || got != want {
			t.Errorf("parseJump(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{"ops@", "bastion:99999"} {
		if _, err := parseJump(in); err == nil {
			t.Errorf("parseJump(%q) succeeded", in)
		}
	}
}

// Load applies ~/.ssh/config, and an explicit DEPLOY_PORT stays.
func TestLoad_SSHConfig(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, ".env.deploy.production")
	sshConfig := writeSSHConfig(t, "Host *\n  Port 2222\n")
	for content, want := range map[string]int{
		minimalEnvFile:                      2222,
		minimalEnvFile + "DEPLOY_PORT=22\n": 22,
	} {
		writeFile(t, env, content, 0o600)
		f, err := Load(t.Context(), env, Options{LookupEnv: noEnv, SSHConfigFile: sshConfig})
		if err != nil || f.Config.Port != want {
			t.Fatalf("Load = %+v, %v; want port %d", f, err, want)
		}
	}

	unsupported := writeSSHConfig(t, "Match exec \"true\"\n  Port 9\n")
	f, err := Load(t.Context(), env, Options{LookupEnv: noEnv, SSHConfigFile: unsupported})
	if err != nil || len(f.Warnings) != 1 || !strings.Contains(f.Warnings[0], "cannot read") {
		t.Fatalf("Load with an unreadable ssh config = %+v, %v", f, err)
	}
}
