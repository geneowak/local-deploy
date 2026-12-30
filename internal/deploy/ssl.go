package deploy

import (
	"context"
	"fmt"
	"strings"

	"github.com/geneowak/local-deploy/internal/ui"
)

// SSLOptions are the command-line options of `ssl`.
type SSLOptions struct {
	Force bool // skip the confirmation
}

// SSL obtains a Let's Encrypt certificate for the site's domains and serves the site over
// HTTPS. The site must have an active release, because Certbot verifies the domain over HTTP.
func SSL(ctx context.Context, d Deps, s Site, opts SSLOptions) error {
	cfg := s.Config
	st, err := loadSite(ctx, d.Host, s)
	if err != nil {
		return err
	}
	if st.Status != StatusActive || st.ActivePort() == 0 {
		return ui.WithHint(fmt.Errorf("%s has no active release", cfg.Domain), "run `local-deploy deploy` before `ssl`")
	}
	account := "no account email"
	if cfg.SSLEmail != "" {
		account = "account email " + cfg.SSLEmail
	}
	question := fmt.Sprintf("Request a Let's Encrypt certificate for %s (%s)?", strings.Join(cfg.AllDomains(), ", "), account)
	if err := Confirm(d, opts.Force, question); err != nil {
		return err
	}

	held, err := lock(ctx, d, s)
	if err != nil {
		return err
	}
	defer held.Release()
	if st, err = loadSite(ctx, d.Host, s); err != nil { // reread under the lock
		return err
	}
	return enableTLS(ctx, d, s, st)
}

func enableTLS(ctx context.Context, d Deps, s Site, st *State) error {
	cfg := s.Config
	d.Console.Stepf("Requesting a Let's Encrypt certificate for %s", cfg.Domain)
	if err := rewriteSite(ctx, d, s, st); err != nil {
		return err
	}
	if err := d.Proxy.EnableTLS(ctx, s.proxySite(st.ActivePort(), true), cfg.SSLEmail); err != nil {
		return err
	}
	st.SSLEnabled = true
	if err := SaveState(ctx, d.Host, s.dir(), st); err != nil {
		return err
	}
	d.Console.Successf("HTTPS enabled for %s", cfg.Domain)
	return nil
}

// rewriteSite writes the site's nginx files before Certbot runs, which replaces stale or
// hand-edited ones that could keep it from answering the challenge. A site that already
// serves HTTPS keeps doing so, unless its certificate is gone and nginx would refuse it.
func rewriteSite(ctx context.Context, d Deps, s Site, st *State) error {
	tls := st.SSLEnabled
	if tls {
		status, err := d.Proxy.Status(ctx, s.proxySite(st.ActivePort(), true))
		if err != nil {
			return err
		}
		tls = status.CertExists
	}
	return d.Proxy.ApplySite(ctx, s.proxySite(st.ActivePort(), tls))
}
