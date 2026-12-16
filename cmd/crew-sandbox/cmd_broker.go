package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/broker"
)

// cmdBroker runs the token broker in the foreground. The private key comes from
// the vault provider, never from argv or a file the operator has to manage.
func cmdBroker(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("broker", flag.ContinueOnError)
	appID := fs.String("app-id", "", "GitHub App ID (not a secret)")
	socket := fs.String("socket", "", "Unix socket to listen on; empty uses the per-user default")
	installation := fs.String("installation", "", "pin the installation ID")
	reposAllow := fs.String("repos-allow", "", "repository allowlist file, one OWNER/NAME per line; empty uses the embedded placeholder example")
	selftest := fs.Bool("selftest", false, "run the signing self-test and exit")
	if err := fs.Parse(args); err != nil {
		return err
	}

	key, err := secret(ctx, "GITHUB_APP_PRIVATE_KEY")
	if err != nil {
		return err
	}
	cfg := broker.Config{
		AppID:          *appID,
		PrivateKey:     key,
		Socket:         *socket,
		InstallationID: *installation,
	}
	if *reposAllow != "" {
		repos, err := os.ReadFile(*reposAllow)
		if err != nil {
			return fmt.Errorf("repos allowlist: %w", err)
		}
		cfg.Repos = repos
	}
	if *selftest {
		return broker.SelfTest(ctx, cfg)
	}
	p, err := broker.Command(ctx, cfg)
	if err != nil {
		return err
	}
	defer p.Cleanup()
	return runForeground(p.Cmd)
}
