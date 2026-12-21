package remote_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/geneowak/local-deploy/internal/helper"
	"github.com/geneowak/local-deploy/internal/remote"
)

var applyArgs = []string{"/opt/deployments", "app_example_com"}

const payload = "upstream dXBzdHJlYW0=\n"

func TestPrivileged_SudoMode(t *testing.T) {
	s := startServer(t)
	asked := 0
	c := dial(t, s, remote.Options{SudoPassword: func() (string, error) { asked++; return s.sudoPass, nil }})

	if mode, err := c.PrivilegeMode(t.Context()); err != nil || mode != remote.PrivilegeSudo || asked != 0 {
		t.Fatalf("PrivilegeMode = %q, %v (password asked %d times)", mode, err, asked)
	}
	out, err := c.Privileged(t.Context(), helper.NginxApply, applyArgs, []byte(payload))
	if err != nil {
		t.Fatal(err)
	}
	// The embedded script runs through sh -c; the payload follows the password line.
	want := "SUDO:sh -c " + remote.Quote(helper.Script) + " helper 'nginx-apply' '/opt/deployments' 'app_example_com'\nSTDIN:" + payload
	if out != want {
		t.Fatalf("Privileged output:\n%.300s\nwant:\n%.300s", out, want)
	}
	if !strings.Contains(s.commands(), "sudo -S -k -p '' -- sh -c ") {
		t.Fatalf("a payload was sent without sudo -k:\n%.300s", s.commands())
	}
	assertNoPassword(t, s, out)
}

func TestPrivileged_HelperMode(t *testing.T) {
	s := startServer(t)
	s.helper = helper.ProtocolString
	c := dial(t, s, remote.Options{})
	if mode, err := c.PrivilegeMode(t.Context()); err != nil || mode != remote.PrivilegeHelper {
		t.Fatalf("PrivilegeMode = %q, %v", mode, err)
	}
	out, err := c.Privileged(t.Context(), helper.NginxApply, applyArgs, []byte(payload))
	if err != nil || out != "HELPER:'nginx-apply' '/opt/deployments' 'app_example_com'\nSTDIN:"+payload {
		t.Fatalf("Privileged = %q, %v", out, err)
	}
	// Arguments stay single shell words.
	out, err = c.Privileged(t.Context(), helper.PreparePath, []string{"/opt/deployments", "x'; rm -rf / #"}, nil)
	if err != nil || !strings.Contains(out, `'x'\''; rm -rf / #'`) {
		t.Fatalf("quoted argument: %q, %v", out, err)
	}
}

func TestPrivileged_ModeSelection(t *testing.T) {
	s := startServer(t)
	password := func() (string, error) { return s.sudoPass, nil }

	// auto falls back to sudo for an outdated helper; helper refuses it.
	s.helper = "0"
	auto := dial(t, s, remote.Options{SudoPassword: password})
	if mode, _ := auto.PrivilegeMode(t.Context()); mode != remote.PrivilegeSudo {
		t.Fatalf("auto with an outdated helper = %q", mode)
	}
	strict := dial(t, s, remote.Options{Privilege: remote.PrivilegeHelper})
	if _, err := strict.Privileged(t.Context(), helper.Version, nil, nil); !errors.Is(err, remote.ErrHelperUnavailable) || !strings.Contains(err.Error(), `protocol "0"`) {
		t.Fatalf("helper mode with an outdated helper = %v", err)
	}
	s.helper = ""
	strict = dial(t, s, remote.Options{Privilege: remote.PrivilegeHelper})
	if _, err := strict.PrivilegeMode(t.Context()); !errors.Is(err, remote.ErrHelperUnavailable) {
		t.Fatalf("helper mode without a helper = %v", err)
	}

	// sudo never uses the helper, even when it is installed.
	s.helper = helper.ProtocolString
	sudo := dial(t, s, remote.Options{Privilege: remote.PrivilegeSudo, SudoPassword: password})
	if out, err := sudo.Privileged(t.Context(), helper.CertInfo, applyArgs, nil); err != nil || !strings.HasPrefix(out, "SUDO:sh -c ") {
		t.Fatalf("sudo mode = %q, %v", out, err)
	}

	// A reconnect, as init does after installing the helper, decides again.
	s.helper = ""
	c := dial(t, s, remote.Options{SudoPassword: password})
	if mode, _ := c.PrivilegeMode(t.Context()); mode != remote.PrivilegeSudo {
		t.Fatalf("before install = %q", mode)
	}
	s.helper = helper.ProtocolString
	if err := c.Reconnect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mode, _ := c.PrivilegeMode(t.Context()); mode != remote.PrivilegeHelper {
		t.Fatalf("after install and reconnect = %q", mode)
	}

	s.nopasswd, s.helper = true, ""
	nopass := dial(t, s, remote.Options{})
	if mode, _ := nopass.PrivilegeMode(t.Context()); mode != "sudo-nopasswd" {
		t.Fatalf("passwordless sudo = %q", mode)
	}
	if out, err := nopass.Privileged(t.Context(), helper.NginxApply, applyArgs, []byte(payload)); err != nil || !strings.HasSuffix(out, "\nSTDIN:"+payload) {
		t.Fatalf("passwordless Privileged = %q, %v", out, err)
	}

	opts := remote.Options{Host: s.host, Port: s.portNum(), User: "deploy", HostKeys: pinned(t, s), Privilege: "root"}
	if _, err := remote.Dial(t.Context(), opts); err == nil || !strings.Contains(err.Error(), `"root"`) {
		t.Fatalf("Dial with an unknown privilege mode = %v", err)
	}
}

// The sudo password goes over stdin only: never in a command line, never in output.
func TestSudoPassword_NeverInArgvOrOutput(t *testing.T) {
	s := startServer(t)
	c := dial(t, s, remote.Options{SudoPassword: func() (string, error) { return s.sudoPass, nil }})
	out, err := c.RunSudo(t.Context(), "id")
	if err != nil {
		t.Fatal(err)
	}
	assertNoPassword(t, s, out)
	out, err = c.Privileged(t.Context(), helper.NginxRemove, applyArgs, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertNoPassword(t, s, out)
	if pw, err := c.SudoPassword(t.Context()); err != nil || pw != s.sudoPass {
		t.Fatalf("SudoPassword = %q, %v", pw, err)
	}

	wrong := dial(t, s, remote.Options{SudoPassword: func() (string, error) { return "wrong-" + s.sudoPass, nil }})
	if _, err := wrong.Privileged(t.Context(), helper.NginxRemove, applyArgs, nil); err == nil || strings.Contains(err.Error(), s.sudoPass) {
		t.Fatalf("wrong password error = %v", err)
	}
	assertNoPassword(t, s, "")
}

func assertNoPassword(t *testing.T, s *testServer, out string) {
	t.Helper()
	if strings.Contains(s.commands(), s.sudoPass) {
		t.Fatal("the sudo password appeared in a command line")
	}
	if strings.Contains(out, s.sudoPass) {
		t.Fatal("the sudo password appeared in the output")
	}
}
