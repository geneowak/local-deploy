// Package cli maps the local-deploy command line onto the deploy package. It parses flags,
// loads the env file, connects to the host and builds deploy.Deps; the deployment logic
// itself lives in deploy.
package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/geneowak/local-deploy/internal/config"
	"github.com/geneowak/local-deploy/internal/deploy"
	"github.com/geneowak/local-deploy/internal/docker"
	"github.com/geneowak/local-deploy/internal/drivers"
	"github.com/geneowak/local-deploy/internal/proxy"
	"github.com/geneowak/local-deploy/internal/selfupdate"
	"github.com/geneowak/local-deploy/internal/ui"
)

// Conn is an open connection to the deployment host.
type Conn interface {
	deploy.Host
	// HostKeyLine is the known_hosts line of the host key the connection verified.
	HostKeyLine() string
	// SudoPassword returns the sudo password, checked against the host, or "" when sudo
	// needs none.
	SudoPassword(ctx context.Context) (string, error)
	Close() error
}

// App is the program's environment: its streams and the external systems it uses. New
// returns the real ones; tests replace fields with fakes.
type App struct {
	In io.Reader
	// Terminal reports whether In is a terminal. Without one nothing prompts: a needed
	// confirmation fails with a hint naming the flag, instead of reading EOF as "no".
	Terminal bool
	Out      io.Writer // command output: status, logs, lists
	Err      io.Writer // progress, prompts and warnings
	// ErrTerminal reports whether Err is a terminal, where a person sees notices.
	ErrTerminal bool
	Dir         string // project directory; empty means the working directory
	LookupEnv   func(key string) (string, bool)
	// SSHConfigFile is the ssh client configuration read for DEPLOY_HOST, normally
	// ~/.ssh/config; empty skips it.
	SSHConfigFile string

	// Connect opens the connection to the host in cfg, asking p for secrets it needs.
	Connect func(ctx context.Context, cfg *config.Config, p *ui.Prompter) (Conn, error)
	Docker  deploy.Docker
	Proxy   func(host deploy.Host) proxy.Proxy
	Now     func() time.Time
	// Exec runs a local program, gh or glab, with stdin and returns its output (stdout,
	// and stderr too when it fails).
	Exec func(ctx context.Context, name string, args []string, stdin []byte) ([]byte, error)
	// Updates finds and installs new versions of this program; nil never checks.
	Updates *selfupdate.Updater
}

// New returns an App using the process's streams, SSH, the local docker CLI and nginx.
func New() *App {
	var sshConfig string
	if home, err := os.UserHomeDir(); err == nil {
		sshConfig = filepath.Join(home, ".ssh", "config")
	}
	return &App{
		SSHConfigFile: sshConfig,
		In:            os.Stdin,
		Terminal:      ui.IsTerminal(os.Stdin),
		Out:           os.Stdout,
		Err:           os.Stderr,
		ErrTerminal:   ui.IsTerminal(os.Stderr),
		LookupEnv:     os.LookupEnv,
		Connect:       dialSSH,
		Docker:        docker.CLI{},
		Proxy:         func(h deploy.Host) proxy.Proxy { return proxy.NewNginx(h) },
		Now:           time.Now,
		Exec:          execProgram,
		Updates:       selfupdate.New(version),
	}
}

func execProgram(ctx context.Context, name string, args []string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return append(stdout.Bytes(), stderr.Bytes()...), err
	}
	return stdout.Bytes(), nil
}

// Run executes the command line args (without the program name). Unlike Main, it does
// not report the outcome.
func (a *App) Run(ctx context.Context, args []string) error {
	_, err := a.execute(ctx, args)
	return err
}

func (a *App) execute(ctx context.Context, args []string) (*invocation, error) {
	inv, root := a.newRoot()
	root.SetArgs(args)
	err := root.ExecuteContext(ctx)
	if err != nil && !inv.started { // flags, arguments or the command name were wrong
		err = usageError{err}
	}
	if inv.con != nil {
		inv.con.EndGroup()
	}
	return inv, err
}

// invocation is one run of the program: the App plus what the global flags decided.
type invocation struct {
	*App
	env, configFile string
	envFile         string // the env file that site loaded
	verbose, noTTY  bool
	lockTimeout     time.Duration
	output          string // --output: text or json
	ci              string // the CI provider (see ciProvider), or "" outside CI
	started         bool   // the command line was valid and the command started

	// What the command reports when it ends (see result).
	command  string               // such as "deploy"
	domain   string               // the site's, once its env file is loaded
	live     *deploy.State        // the state a deploy or rollback left
	status   *deploy.StatusReport // the report of status
	ciReport *ciReport            // the outcome of a ci command

	con    *ui.Console
	prompt *ui.Prompter // the only reader of In, so piped answers are never lost
}

// start applies the global flags; it runs before every command.
func (inv *invocation) start(c *cobra.Command) error {
	inv.command = strings.TrimPrefix(c.CommandPath(), c.Root().Name()+" ")
	switch inv.output {
	case "text":
	case "json":
		if !slices.Contains(jsonCommands, inv.command) {
			return fmt.Errorf("`%s` does not support --output json", inv.command)
		}
	default:
		return fmt.Errorf("--output must be text or json, not %q", inv.output)
	}
	inv.started = true
	inv.con = ui.NewConsole(inv.Err, inv.noTTY)
	switch inv.ci {
	case "github":
		inv.con.SetGroups(ui.GitHubGroups)
	case "gitlab":
		inv.con.SetGroups(ui.GitLabSections)
	}
	inv.prompt = ui.NewPrompter(c.Context(), inv.In, inv.Err, inv.Terminal && !inv.noTTY)
	inv.checkForUpdate(c.Context())
	return nil
}

// site loads the env file and resolves the site it describes. overrides are DEPLOY_*
// values from command-line flags. Its errors are usage errors.
func (inv *invocation) site(ctx context.Context, overrides map[string]string) (deploy.Site, error) {
	dir := inv.Dir
	if dir == "" {
		var err error
		if dir, err = os.Getwd(); err != nil {
			return deploy.Site{}, err
		}
	}
	file, err := config.ResolvePath(dir, inv.env, inv.configFile)
	if err != nil {
		return deploy.Site{}, usageError{err}
	}
	f, err := config.Load(ctx, file, config.Options{
		Defaults: driverDefaults, Overrides: overrides, LookupEnv: inv.LookupEnv, SSHConfigFile: inv.SSHConfigFile,
	})
	switch {
	case errors.Is(err, config.ErrEnvFileTracked):
		return deploy.Site{}, usageError{ui.WithHint(err, fmt.Sprintf("run `git rm --cached %s`, commit, and rotate every secret the file held", filepath.Base(file)))}
	case errors.Is(err, config.ErrEnvFileNotIgnored):
		return deploy.Site{}, usageError{ui.WithHint(err, "add `.env.deploy*` and `!.env.deploy.example` to .gitignore")}
	case err != nil:
		return deploy.Site{}, usageError{err}
	}
	inv.domain, inv.envFile = f.Config.Domain, file
	inv.hideServer(f.Config)
	for _, w := range f.Warnings {
		inv.con.Warnf("%s", w)
	}
	d, _ := drivers.Lookup(f.Config.App) // driverDefaults has checked it exists
	return deploy.NewSite(d, f.Config, f.AppEnv, dir), nil
}

func driverDefaults(app string) (config.Defaults, error) {
	d, ok := drivers.Lookup(app)
	if !ok {
		return config.Defaults{}, ui.WithHint(fmt.Errorf("unknown DEPLOY_APP %q", app), "run `local-deploy drivers` to list the drivers")
	}
	return deploy.ConfigDefaults(d), nil
}

// remote connects to the site's host and runs fn with the resulting Deps.
func (inv *invocation) remote(ctx context.Context, s deploy.Site, fn func(deploy.Deps) error) error {
	return inv.connected(ctx, s, func(_ Conn, d deploy.Deps) error { return fn(d) })
}

// connected is remote for commands that also need the connection itself.
func (inv *invocation) connected(ctx context.Context, s deploy.Site, fn func(Conn, deploy.Deps) error) error {
	if err := inv.requireHostPin(s); err != nil {
		return err
	}
	conn, err := inv.Connect(ctx, s.Config, inv.prompt)
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(conn, deploy.Deps{
		Host:    conn,
		Proxy:   inv.Proxy(conn),
		Docker:  inv.Docker,
		Console: inv.con,
		Prompt:  inv.prompt,
		Now:     inv.Now,
		Origin:  inv.origin(ctx, s.Project),

		LockTimeout: inv.lockTimeout,
	})
}

// overrides returns the DEPLOY_* settings given by flags that were set on the command line.
// keys maps flag names to setting keys.
func overrides(c *cobra.Command, keys map[string]string) map[string]string {
	m := map[string]string{}
	for flag, key := range keys {
		if f := c.Flags().Lookup(flag); f != nil && f.Changed {
			m[key] = f.Value.String()
		}
	}
	return m
}
