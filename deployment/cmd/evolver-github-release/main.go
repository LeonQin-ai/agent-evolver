package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"

	"agent-evolver/internal/controlplane"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := controlplane.RunGitHubRelease(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
