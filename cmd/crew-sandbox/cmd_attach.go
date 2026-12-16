package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

// cmdAttach opens an interactive session in the guest as the unprivileged agent
// account. It is the only way to reach a full-screen program in the guest: run
// forces --tty=false, so it cannot carry one.
//
// It takes --name and --workdir only. --workspace and --writable are deliberately
// absent: attach runs no command against a mount, and accepting the flags would
// suggest a mount could be added to an instance that already exists.
func cmdAttach(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("attach", flag.ContinueOnError)
	var f guestFlags
	fs.StringVar(&f.name, "name", "crew-sandbox", "Lima instance name")
	fs.StringVar(&f.workdir, "workdir", "", "directory inside the guest to start in")
	if err := fs.Parse(args); err != nil {
		return err
	}
	argv := fs.Args()

	g := lima.Guest{Name: f.name}
	// StartForAttach, not Start: attach runs nothing against a mount, so an instance
	// created with a workspace must still be attachable.
	if err := g.StartForAttach(); err != nil {
		return err
	}

	err := g.Attach(ctx, argv, f.workdir, os.Stdin, os.Stdout, os.Stderr)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitError{code: exitErr.ExitCode()}
	}
	return err
}
