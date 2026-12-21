// Command local-deploy deploys Docker Compose apps from a developer machine to a server
// over SSH with zero downtime.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/geneowak/local-deploy/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.New().Main(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}
