package main

import (
	"context"
	"flag"
	"fmt"
)

func cmdUp(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	var f guestFlags
	f.bind(fs)
	f.bindSizes(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	g, err := f.guest()
	if err != nil {
		return err
	}
	if err := g.Start(); err != nil {
		return err
	}
	fmt.Printf("crew-sandbox: %s is running\n", g.Name)
	return nil
}
