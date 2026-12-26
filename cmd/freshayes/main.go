// Command freshayes is the standalone FreshAyes review CLI.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/aresowj/freshayes/internal/brand"
	"github.com/aresowj/freshayes/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	registry := cli.NewRegistry()
	if err := cli.RegisterCommands(registry); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", brand.Name, err)
		os.Exit(cli.ExitInvalid)
	}
	if err := cli.RegisterCICommands(registry); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", brand.Name, err)
		os.Exit(cli.ExitInvalid)
	}
	app, err := cli.NewApp(cli.Options{
		Stdin:  os.Stdin,
		Stdout: os.Stdout,
		Stderr: os.Stderr,
	}, registry)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", brand.Name, err)
		os.Exit(cli.ExitInvalid)
	}
	os.Exit(app.Run(ctx, os.Args[1:]))
}
