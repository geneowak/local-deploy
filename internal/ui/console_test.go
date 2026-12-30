package ui_test

import (
	"bytes"
	"regexp"
	"slices"
	"testing"

	"github.com/geneowak/local-deploy/internal/ui"
)

func TestConsole_GitHubGroups(t *testing.T) {
	var out bytes.Buffer
	c := ui.NewConsole(&out, true)
	c.SetGroups(ui.GitHubGroups)
	c.Infof("before any step")
	c.Stepf("Building 100%% of it")
	c.Successf("Built")
	c.Warnf("slow\nbuild")
	c.Stepf("Sending")
	c.EndGroup()
	c.EndGroup() // nothing open: no output

	want := "    before any step\n" +
		"::group::Building 100%25 of it\n[OK] Built\n::warning::slow%0Abuild\n::endgroup::\n" +
		"::group::Sending\n::endgroup::\n"
	if out.String() != want {
		t.Fatalf("output:\n%q\nwant\n%q", out.String(), want)
	}
	if !slices.Equal(c.Warnings(), []string{"slow\nbuild"}) {
		t.Fatalf("Warnings() = %q", c.Warnings())
	}
}

func TestConsole_Mask(t *testing.T) {
	for groups, want := range map[ui.GroupStyle]string{
		ui.GitHubGroups: "::add-mask::203.0.113.10\n", ui.GitLabSections: "", ui.NoGroups: "",
	} {
		var out bytes.Buffer
		c := ui.NewConsole(&out, true)
		c.SetGroups(groups)
		c.Mask("203.0.113.10")
		c.Mask("") // GitHub warns about an empty mask
		if out.String() != want {
			t.Errorf("groups %d: output %q, want %q", groups, out.String(), want)
		}
	}
}

func TestConsole_GitLabSections(t *testing.T) {
	var out bytes.Buffer
	c := ui.NewConsole(&out, true)
	c.SetGroups(ui.GitLabSections)
	c.Stepf("Building")
	c.Warnf("slow")
	c.Stepf("Sending")
	c.EndGroup()

	re := regexp.MustCompile(`^\x1b\[0Ksection_start:\d+:local_deploy_step_1\r\x1b\[0K==> Building\n` +
		`\[WARN\] slow\n` +
		`\x1b\[0Ksection_end:\d+:local_deploy_step_1\r\x1b\[0K\n` +
		`\x1b\[0Ksection_start:\d+:local_deploy_step_2\r\x1b\[0K==> Sending\n` +
		`\x1b\[0Ksection_end:\d+:local_deploy_step_2\r\x1b\[0K\n$`)
	if !re.MatchString(out.String()) {
		t.Fatalf("output:\n%q", out.String())
	}
}

func TestConsole_PlainHasNoGroups(t *testing.T) {
	var out bytes.Buffer
	c := ui.NewConsole(&out, true)
	c.Stepf("Building")
	c.Warnf("slow")
	c.EndGroup()
	if out.String() != "==> Building\n[WARN] slow\n" {
		t.Fatalf("output: %q", out.String())
	}
}
