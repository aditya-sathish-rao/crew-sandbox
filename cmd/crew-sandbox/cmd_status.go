package main

import (
	"context"
	"flag"
	"fmt"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

func cmdStatus(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	var f guestFlags
	f.bind(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	g, err := f.guest()
	if err != nil {
		return err
	}
	status, err := g.Status()
	if err != nil {
		return err
	}
	if status == lima.StatusUnknown {
		fmt.Printf("crew-sandbox: %s does not exist\n", g.Name)
		return nil
	}
	fmt.Printf("crew-sandbox: %s is %s\n", g.Name, status)
	return nil
}
