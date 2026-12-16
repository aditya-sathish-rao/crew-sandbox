package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/proxy"
)

// cmdProxy runs the egress proxy in the foreground. The model key comes from the
// vault provider; the guest's model token is read from the guest, so neither is
// baked into the binary. The provider is a setting: the operator names the
// upstream and the secret that authenticates it, so the gateway serves any
// provider rather than one hardcoded vendor.
func cmdProxy(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("proxy", flag.ContinueOnError)
	var f guestFlags
	f.bind(fs)
	port := fs.Int("port", 0, "listen port (default 3128)")
	selftest := fs.Bool("selftest", false, "run the ClientHello parser self-test and exit")
	providerName := fs.String("model-provider", "model", "provider label used in logs")
	upstream := fs.String("model-upstream", "", "model provider base URL; empty disables the gateway")
	keyEnv := fs.String("model-key-env", "CREW_MODEL_KEY", "vault secret name holding the model key")
	keyHashOut := fs.String("key-hash-out", "", "write the model key's SHA-256 to this file, for the model gate")
	modelPort := fs.Int("model-port", 0, "model gateway listen port (default 3130)")
	egressAllow := fs.String("egress-allow", "", "hostname allowlist file; empty uses the embedded example")
	modelTokenFile := fs.String("model-token-file", "", "read the model token from this file instead of the guest")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// The self-test exercises the ClientHello parser and needs no secret, so it
	// runs before the vault is touched. Asking for a key first would make a
	// secret-free check depend on an interactive vault prompt.
	if *selftest {
		return proxy.SelfTest(ctx, proxy.Config{Port: *port})
	}

	cfg := proxy.Config{
		Provider: proxy.Provider{
			Name:     *providerName,
			Upstream: *upstream,
		},
		Port:        *port,
		ModelPort:   *modelPort,
		KeyHashPath: *keyHashOut,
	}
	if *egressAllow != "" {
		allow, err := os.ReadFile(*egressAllow)
		if err != nil {
			return fmt.Errorf("egress allowlist: %w", err)
		}
		cfg.Allow = allow
	}

	// The model key is optional. Egress enforcement does not need it, and a proxy
	// that refuses to start without a model key cannot enforce egress on a host
	// where the model is not in use. A missing key disables the model gateway and
	// leaves the allowlist in force. With no upstream configured there is nothing
	// to authenticate, so the vault is not consulted at all.
	if cfg.Provider.Upstream != "" {
		key, err := secret(ctx, *keyEnv)
		if err != nil {
			fmt.Fprintf(os.Stderr, "crew-sandbox: model gateway disabled: %v\n", err)
		}
		cfg.ModelKey = key
	}

	// The model token is what the client presents to the gateway; the model key is
	// what the gateway presents upstream. They are independent, and the token is
	// never the key.
	//
	// There can be two clients on one gateway. A machine that runs the fleet in a
	// guest and also as a dedicated macOS account has a token in each place, and
	// both must be accepted. The guest's token is read from the guest; the host
	// account's comes from a file the operator owns, named by --model-token-file.
	// Either source alone is a complete configuration.
	if *modelTokenFile != "" {
		token, err := os.ReadFile(*modelTokenFile)
		if err != nil {
			return fmt.Errorf("model token file: %w", err)
		}
		cfg.ModelToken = strings.TrimSpace(string(token))
		if cfg.ModelToken == "" {
			return fmt.Errorf("model token file %s is empty", *modelTokenFile)
		}
	}

	// The guest's token lives in the guest. Reading it here keeps it out of the
	// host's environment and out of the binary's configuration. A guest that is not
	// running is not an error: a host-only fleet has no guest at all, and a machine
	// that runs the fleet as a dedicated macOS account may never have created one.
	//
	// A guest that is running but has no token yet is also not an error: the token
	// is created inside the VM, so a proxy started before the guest's first boot
	// would otherwise refuse to start and never come back.
	if g, err := f.guest(); err == nil {
		// The token is 0644 by design, so the agent account can read it without
		// sudo; Run already drops to agent, and a nested `sudo -n` would fail there.
		if token, err := g.Run([]string{"cat", "/etc/crew-model-token"}, ""); err == nil {
			token = strings.TrimSpace(token)
			if token != "" && token != cfg.ModelToken {
				cfg.ModelTokens = append(cfg.ModelTokens, token)
			}
		}
	}

	p, err := proxy.Command(ctx, cfg)
	if err != nil {
		return err
	}
	defer p.Cleanup()
	return runForeground(p.Cmd)
}
