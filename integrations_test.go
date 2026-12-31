package main

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The CI integrations are YAML that no Go code reads. These tests parse
// them and check that they agree with each other and with the workflows `ci setup` writes.

func TestActionInputs(t *testing.T) {
	var action struct {
		Name, Description string
		Inputs            map[string]struct {
			Required bool
		}
		Runs struct {
			Using string
			Steps []struct {
				Run string
				Env map[string]string
			}
		}
	}
	readYAML(t, "action.yml", &action)
	if action.Runs.Using != "composite" {
		t.Fatalf("runs.using = %q", action.Runs.Using)
	}
	// Another account owns github.com/local-deploy, so the Marketplace refuses that name.
	if action.Name == "" || action.Name == "local-deploy" || action.Description == "" || len(action.Description) > 125 {
		t.Errorf("name %q or description %q does not suit the GitHub Marketplace", action.Name, action.Description)
	}
	for _, name := range []string{"version", "config", "args", "working-directory", "verify-signature", "binary"} {
		if _, ok := action.Inputs[name]; !ok {
			t.Errorf("action.yml lacks the input %q", name)
		}
	}
	// Inputs reach the scripts through env only: an ${{ inputs.x }} inside run would let
	// a crafted value inject shell code.
	for _, step := range action.Runs.Steps {
		if strings.Contains(step.Run, "${{") {
			t.Errorf("a run script interpolates an expression; pass it through env:\n%s", step.Run)
		}
	}

	// The workflows that `ci setup --write-workflow` generates pass only inputs the Action has.
	goldens, _ := filepath.Glob("internal/ci/testdata/github-*.yml")
	if len(goldens) == 0 {
		t.Fatal("no generated GitHub workflows in internal/ci/testdata")
	}
	for _, golden := range goldens {
		var wf struct {
			Jobs map[string]struct {
				Steps []struct {
					Uses string
					With map[string]string
				}
			}
		}
		readYAML(t, golden, &wf)
		used := false
		for _, job := range wf.Jobs {
			for _, step := range job.Steps {
				if !strings.HasPrefix(step.Uses, "geneowak/local-deploy@") {
					continue
				}
				used = true
				for name := range step.With {
					if _, ok := action.Inputs[name]; !ok {
						t.Errorf("%s passes %q, which action.yml does not take", golden, name)
					}
				}
			}
		}
		if !used {
			t.Errorf("%s does not use the Action", golden)
		}
	}
}

func TestGitLabTemplate(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("templates", "gitlab", "deploy.yml"))
	if err != nil {
		t.Fatal(err)
	}
	// A GitLab CI/CD template is two documents: the spec of its inputs, then the jobs.
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	var header struct {
		Spec struct {
			Inputs map[string]struct {
				Default *string
			}
		}
	}
	if err := dec.Decode(&header); err != nil {
		t.Fatalf("spec document: %v", err)
	}
	var jobs map[string]map[string]any
	if err := dec.Decode(&jobs); err != nil {
		t.Fatalf("jobs document: %v", err)
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		t.Fatalf("more than two documents: %v", err)
	}

	declared := slices.Sorted(maps.Keys(header.Spec.Inputs))
	for _, m := range regexp.MustCompile(`\$\[\[ inputs\.([a-z-]+) \]\]`).FindAllStringSubmatch(string(raw), -1) {
		if !slices.Contains(declared, m[1]) {
			t.Errorf("the template uses the undeclared input %q", m[1])
		}
	}
	for _, required := range []string{"environment", "version"} {
		if in, ok := header.Spec.Inputs[required]; !ok || in.Default != nil {
			t.Errorf("input %q should exist and have no default", required)
		}
	}
	job, ok := jobs["deploy-$[[ inputs.environment ]]"]
	if !ok || len(jobs) != 1 {
		t.Fatalf("jobs: %v", slices.Collect(maps.Keys(jobs)))
	}
	for _, key := range []string{"image", "services", "variables", "environment", "resource_group", "rules", "script"} {
		if _, ok := job[key]; !ok {
			t.Errorf("the job lacks %s", key)
		}
	}
	if script, _ := job["script"].([]any); len(script) != 1 || !strings.Contains(script[0].(string), `--config "$DEPLOY_CONFIG"`) {
		t.Errorf("script = %v", job["script"])
	}
}

func TestWorkflowsParse(t *testing.T) {
	files, _ := filepath.Glob(".github/workflows/*.yml")
	for _, f := range files {
		var wf struct {
			Jobs map[string]any
		}
		readYAML(t, f, &wf)
		if len(wf.Jobs) == 0 {
			t.Errorf("%s has no jobs", f)
		}
	}
}

// A tag can be moved to other code, which would then run with this repository's secrets, or
// with those of the projects that use the Action. A commit cannot.
func TestActionsArePinned(t *testing.T) {
	files := []string{"action.yml"}
	for _, pattern := range []string{".github/workflows/*.yml", "internal/ci/testdata/github-*.yml"} {
		matches, _ := filepath.Glob(pattern)
		files = append(files, matches...)
	}
	uses := regexp.MustCompile(`(?m)^\s*(?:- )?uses: (.+)$`)
	pinned := regexp.MustCompile(`^(\./.*|[\w./-]+@[0-9a-f]{40} # v\S+)$`)
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range uses.FindAllStringSubmatch(string(raw), -1) {
			if !pinned.MatchString(m[1]) {
				t.Errorf("%s: pin %q to a commit, with its version in a comment", f, m[1])
			}
		}
	}
}

func readYAML(t *testing.T, name string, v any) {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

// GitHub shows a broken issue form as a plain text box, without saying why.
func TestIssueForms(t *testing.T) {
	forms, err := filepath.Glob(".github/ISSUE_TEMPLATE/*.yml")
	if err != nil || len(forms) < 3 {
		t.Fatalf("issue templates = %v, %v", forms, err)
	}
	for _, f := range forms {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if filepath.Base(f) == "config.yml" {
			var config struct {
				BlankIssuesEnabled bool                                `yaml:"blank_issues_enabled"`
				ContactLinks       []struct{ Name, URL, About string } `yaml:"contact_links"`
			}
			if err := yaml.Unmarshal(data, &config); err != nil || len(config.ContactLinks) == 0 {
				t.Errorf("%s: %v, %+v", f, err, config)
			}
			continue
		}
		var form struct {
			Name, Description string
			Body              []struct {
				Type, ID   string
				Attributes struct{ Label, Value string }
			}
		}
		if err := yaml.Unmarshal(data, &form); err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if form.Name == "" || form.Description == "" || len(form.Body) == 0 {
			t.Errorf("%s: an issue form needs name, description and body", f)
		}
		ids := map[string]bool{}
		for _, field := range form.Body {
			if field.Type == "markdown" {
				continue
			}
			if field.ID == "" || field.Attributes.Label == "" || ids[field.ID] {
				t.Errorf("%s: field %+v needs a unique id and a label", f, field)
			}
			ids[field.ID] = true
		}
	}
}
