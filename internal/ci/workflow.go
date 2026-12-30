package ci

import (
	"bytes"
	"embed"
	"path"
	"text/template"
)

//go:embed templates/*.tmpl
var templates embed.FS

// Workflow describes the CI file that deploys one environment.
type Workflow struct {
	Provider string // GitHub or GitLab
	Scope    string // GitHub's secret scope
	Env      string
	Version  string // the local-deploy release the pipeline installs, such as v0.1.0, or "latest"
	// ActionRef is the ref of the GitHub Action: the release's commit with its version in a
	// comment, the release's tag when the commit is unknown, or main for a development build.
	ActionRef string
	ARM64     bool // the server is arm64, so GitHub runs the job on an arm64 runner
	Sudo      bool // DEPLOY_PRIVILEGE=sudo with a password: pass DEPLOY_SUDO_PASSWORD
}

// Path is where the file goes in the repository: one file per environment, so that
// generating one never touches another, or files the user wrote.
func (w Workflow) Path() string {
	if w.Provider == GitLab {
		return path.Join(".gitlab", "deploy-"+w.Env+".yml")
	}
	return path.Join(".github", "workflows", "deploy-"+w.Env+".yml")
}

// Production reports whether the environment deploys from tags rather than from main.
func (w Workflow) Production() bool { return w.Env == "production" || w.Env == "prod" }

// Secret returns the stored name of the secret that local-deploy reads as base.
func (w Workflow) Secret(base string) string { return Setup{Scope: w.Scope, Env: w.Env}.name(base) }

// Suffix is the suffix of repository-scoped secret names.
func (w Workflow) Suffix() string { return Suffix(w.Env) }

// Render returns the file's content.
func (w Workflow) Render() ([]byte, error) {
	name := "github.yml.tmpl"
	if w.Provider == GitLab {
		name = "gitlab.yml.tmpl"
	}
	t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").ParseFS(templates, "templates/"+name)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, w); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
