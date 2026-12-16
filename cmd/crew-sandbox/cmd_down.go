package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/broker"
)

func cmdDown(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("down", flag.ContinueOnError)
	var f guestFlags
	f.bind(fs)
	brokerSocket := fs.String("broker-socket", "", "socket of the running token broker; empty uses the default")
	if err := fs.Parse(args); err != nil {
		return err
	}
	g, err := f.guest()
	if err != nil {
		return err
	}
	// Stopping the guest interrupts whatever is resident in it, so it takes the same
	// lock a run does: an operator who stops the guest underneath a task destroys that
	// task's work. Killing the run releases the lock, and that is the way through.
	lock, err := lockGuest("down", g.Name)
	if err != nil {
		return err
	}
	defer releaseGuest(lock)

	// Stop before revoking: a token minted while the guest is still up would
	// otherwise survive the sweep. Revoke even if the stop fails, because a
	// credential that outlives the VM is worse than a VM that did not stop.
	// Each half decides the exit status; neither can skip the other.
	stopErr := g.Stop()
	if stopErr != nil {
		fmt.Fprintf(os.Stderr, "crew-sandbox: the guest did not stop; revoking anyway: %v\n", stopErr)
	} else {
		fmt.Printf("crew-sandbox: %s is stopped\n", g.Name)
	}

	socket := *brokerSocket
	if socket == "" {
		socket, err = broker.DefaultSocketPath()
		if err != nil {
			return err
		}
	}

	// The revoke must not be cancelled by a Ctrl-C that interrupted the stop.
	revokeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	revoked, revokeErr := broker.RevokeAll(revokeCtx, socket)
	switch {
	// A socket no broker is listening on is either missing (no broker has run) or
	// present with nothing behind it (a broker that died). Neither is an error: the
	// tokens live only in a broker's memory, so there is nothing left to revoke.
	case errors.Is(revokeErr, syscall.ECONNREFUSED), errors.Is(revokeErr, os.ErrNotExist):
		fmt.Fprintln(os.Stderr, "crew-sandbox: no token broker is running; no tokens to revoke")
		revokeErr = nil
	case revokeErr != nil:
		fmt.Fprintf(os.Stderr, "crew-sandbox: the broker did not revoke its tokens: %v\n", revokeErr)
	default:
		fmt.Printf("crew-sandbox: revoked %d of %d broker tokens\n", revoked.Revoked, revoked.Tasks)
	}
	return errors.Join(stopErr, revokeErr)
}
