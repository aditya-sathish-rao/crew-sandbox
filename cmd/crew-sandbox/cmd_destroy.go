package main

import (
	"context"
	"flag"
	"fmt"
)

func cmdDestroy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("destroy", flag.ContinueOnError)
	var f guestFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	g, err := f.guest()
	if err != nil {
		return err
	}
	// Destroying the guest discards a resident task's disk, so it takes the lock a run
	// does and refuses while one holds it.
	lock, err := lockGuest("destroy", g.Name)
	if err != nil {
		return err
	}
	defer releaseGuest(lock)
	if err := g.Destroy(); err != nil {
		return err
	}
	if err := clearGuestRepository(g.Name); err != nil {
		return err
	}
	fmt.Printf("crew-sandbox: %s is destroyed\n", g.Name)
	return nil
}
