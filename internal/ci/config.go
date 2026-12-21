package ci

import (
	"maps"
	"slices"
	"strings"

	"github.com/geneowak/local-deploy/internal/config"
)

// ConfigOptions say what the CI config keeps of an env file.
type ConfigOptions struct {
	// Set replaces or adds DEPLOY_* values, such as the DEPLOY_HOST that ~/.ssh/config
	// resolved, since a runner has no ~/.ssh/config.
	Set map[string]string
	// KeepApp reports whether an app variable stays. Model A keeps only build args, so the
	// runtime secrets stay on the server; model B (--full) keeps all of them.
	KeepApp func(key string) bool
}

// Config reduces the env file's values to the CI config (PLAN-V2 §8.4): the DEPLOY_*
// settings without credentials, which CI keeps in secrets of their own, and the app
// variables that opts.KeepApp keeps. It returns the file and the keys it dropped.
func Config(values map[string]string, opts ConfigOptions) (content string, dropped []string) {
	out := map[string]string{}
	for k, v := range values {
		switch {
		case slices.Contains(config.CredentialKeys(), k):
			dropped = append(dropped, k)
		case strings.HasPrefix(k, "DEPLOY_"), opts.KeepApp != nil && opts.KeepApp(k):
			out[k] = v
		default:
			dropped = append(dropped, k)
		}
	}
	maps.Copy(out, opts.Set)
	slices.Sort(dropped)
	return config.FormatEnv(out), dropped
}
