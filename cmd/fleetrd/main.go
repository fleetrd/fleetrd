// Command fleetrd plans, approves and runs infrastructure changes.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/fleetrd/fleetrd/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Main(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}
