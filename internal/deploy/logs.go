package deploy

import (
	"context"
	"fmt"
	"io"
	"strconv"

	"github.com/geneowak/local-deploy/internal/ui"
)

// LogsOptions are the command-line options of `logs`.
type LogsOptions struct {
	Follow  bool
	Tail    int
	Service string // a compose service; empty means the active slot
	All     bool   // every service
	Stdout  io.Writer
	Stderr  io.Writer
}

// Logs streams container logs from the host: the active slot's unless Service or All is set.
func Logs(ctx context.Context, d Deps, s Site, opts LogsOptions) error {
	cfg := s.Config
	st, err := LoadState(ctx, d.Host, s.dir())
	if err != nil {
		return err
	}
	if st == nil {
		return fmt.Errorf("%s is not deployed on %s", cfg.Domain, cfg.Host)
	}
	args := []string{"logs", "--tail", strconv.Itoa(opts.Tail)}
	if opts.Follow {
		args = append(args, "-f")
	}
	switch {
	case opts.All:
	case opts.Service != "":
		args = append(args, opts.Service)
	case st.ActiveSlot == "":
		return ui.WithHint(fmt.Errorf("%s has no active release", cfg.Domain), "pass --service <name> or --all")
	default:
		args = append(args, st.ActiveSlot.Service())
	}
	cmd := siteCompose(s.dir(), st.ActiveImage, allProfiles...).String(args...)
	if err := d.Host.RunStreaming(ctx, cmd, nil, opts.Stdout, opts.Stderr); err != nil {
		return fmt.Errorf("logs: %w", err)
	}
	return nil
}
