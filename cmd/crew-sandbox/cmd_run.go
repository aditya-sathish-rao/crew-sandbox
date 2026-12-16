package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/broker"
)

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	var f guestFlags
	f.bind(fs)
	f.bindSizes(fs)
	var repositories repositoryList
	fs.Var(&repositories, "repository", "OWNER/NAME repository to clone inside the guest; no host mount")
	task := fs.String("task", "", "task id for the clone directory and the pushed branch")
	brokerSocket := fs.String("broker-socket", "", "socket of the running token broker; empty uses the default")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// --task and --broker-socket only name something in repository mode. Ignoring them
	// on a mount run would run a different task than the operator described.
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	if len(repositories) == 0 {
		for _, name := range []string{"task", "broker-socket"} {
			if set[name] {
				return fmt.Errorf("run: --%s names a repository-mode run; pass --repository too", name)
			}
		}
	}
	argv := fs.Args()
	if len(argv) == 0 {
		return errors.New("run: no command given; use `crew-sandbox run --repository OWNER/NAME -- COMMAND`")
	}
	// The guest is one machine with one home directory and one credential at a time, so
	// a run is the only task resident in it. The lock is taken before anything touches
	// the guest and released on every way out of this command, including the deferred
	// teardown a repository-mode run does. See residency.go.
	lock, err := lockGuest("run", f.name)
	if err != nil {
		return err
	}
	defer releaseGuest(lock)
	if len(repositories) > 0 {
		// The broker authenticates its caller with the socket's ownership and mode, so
		// the socket path is the whole address. An empty flag takes the same per-user
		// default `crew-sandbox broker` listens on.
		socket := *brokerSocket
		if socket == "" {
			resolved, err := broker.DefaultSocketPath()
			if err != nil {
				return err
			}
			socket = resolved
		}
		return runInRepository(ctx, f, repositories, *task, socket, argv)
	}

	g, err := f.guest()
	if err != nil {
		return err
	}
	if err := g.Start(); err != nil {
		return err
	}

	// Untrusted work runs as the unprivileged agent account; lima.Run applies that
	// wrapper itself, so there is no way for a call site to forget it.
	err = g.RunIO(ctx, argv, f.workdir, os.Stdin, os.Stdout, os.Stderr)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitError{code: exitErr.ExitCode()}
	}
	return err
}
