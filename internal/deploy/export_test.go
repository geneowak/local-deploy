package deploy

import (
	"context"

	"github.com/geneowak/local-deploy/internal/config"
)

// AllocatePorts exposes port allocation, with the host-wide peer checks, to tests.
func AllocatePorts(ctx context.Context, h Host, cfg *config.Config, existing *State) (blue, green int, err error) {
	claimed, err := checkPeers(ctx, h, cfg)
	if err != nil {
		return 0, 0, err
	}
	return allocatePorts(ctx, h, cfg, existing, claimed)
}
