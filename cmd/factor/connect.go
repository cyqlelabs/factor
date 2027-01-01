package main

import (
	"cmp"
	"log/slog"
	"os"

	"golang.org/x/term"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections/cli"
	"github.com/cyqlelabs/factor/internal/version"
)

// runConnected runs the commands that reach a Factor on another computer.
func runConnected(cmd string, args []string) error {
	rendezvous := config.DefaultRendezvous
	if cfg, err := config.Load(""); err == nil {
		rendezvous = cmp.Or(cfg.Swarm.Rendezvous, rendezvous)
	}
	// An agent reads what these commands print, and the link's comings and goings are
	// nothing to it.
	slog.SetLogLoggerLevel(slog.LevelWarn)
	c := &cli.Commands{Connections: cli.Open(cli.Dir()), In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
		Person:     term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())),
		Rendezvous: rendezvous, Version: version.Version}
	defer c.Connections.Close()
	ctx, stop := signalContext()
	defer stop()
	return c.Run(ctx, cmd, args)
}
