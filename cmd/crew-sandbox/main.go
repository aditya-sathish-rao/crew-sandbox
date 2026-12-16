// Command crew-sandbox is the operator's handle on the guest VM. It is the only
// entry point, so the VM is only ever created from the embedded definition and
// every gate runs the same way.
//
// The contract is deliberately tool-agnostic: `crew-sandbox run --repository
// OWNER/NAME -- COMMAND` starts the guest if needed, clones the repository inside it,
// runs COMMAND in that clone and publishes what the agent committed as a branch;
// `--workspace DIR` runs COMMAND against a host directory instead. Either way the
// command's exit status is the one returned. No orchestrator is named here; anything
// that runs commands adapts to this contract in examples/.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/vault"
)

// exitError carries a child process's exit status up to main.
//
// It is returned rather than exiting where the failure happens, because os.Exit
// skips deferred cleanup: the temp directories cmdCheck, cmdBroker and cmdProxy
// defer away are only removed if the command function returns normally. Exiting
// from inside them left crew-gates-* and crew-proxy-* directories behind whenever
// a gate or a service exited non-zero.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func main() {
	err := run(os.Args[1:])
	var exit exitError
	switch {
	case errors.As(err, &exit):
		// The child already wrote its own diagnostics; a "crew-sandbox:" prefix
		// here would misattribute them.
		os.Exit(exit.code)
	case err != nil:
		fmt.Fprintf(os.Stderr, "crew-sandbox: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usage)
		return errors.New("no command given")
	}
	command, rest := args[0], args[1:]

	// SIGHUP is in the list because it is how a terminal tab closing or a lost ssh
	// session ends a long run. Without it the process dies on the default disposition,
	// which skips the deferred forget-and-revoke a repository-mode run depends on.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	switch command {
	case "run":
		return cmdRun(ctx, rest)
	case "apply":
		return cmdApply(ctx, rest)
	case "attach":
		return cmdAttach(ctx, rest)
	case "up":
		return cmdUp(ctx, rest)
	case "down":
		return cmdDown(ctx, rest)
	case "destroy":
		return cmdDestroy(ctx, rest)
	case "status":
		return cmdStatus(ctx, rest)
	case "broker":
		return cmdBroker(ctx, rest)
	case "proxy":
		return cmdProxy(ctx, rest)
	case "check":
		return cmdCheck(ctx, rest)
	case "-h", "--help", "help":
		fmt.Fprint(os.Stdout, usage)
		return nil
	default:
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("unknown command %q", command)
	}
}

// secret resolves a name through the vault chain. The environment is checked
// first: an operator who exported the secret has already made the decision, and
// asking the vault would block on an approval prompt for a value we already have.
// Atomic Vault is the fallback and the default for anyone who has not exported it.
func secret(ctx context.Context, name string) (string, error) {
	// The operator approves a vault prompt by hand, which can take longer than the
	// provider's non-interactive default. The chain still falls through on
	// "not available", so a missing secret fails loudly rather than hanging.
	provider := vault.Chain(vault.FromEnv{}, vault.AtomicVault{Timeout: 60 * time.Second})
	value, err := provider.Get(ctx, name)
	if err != nil {
		return "", fmt.Errorf("%s: %w (export it or set it in Atomic Vault)", name, err)
	}
	return value, nil
}

// runForeground runs a child process to completion with the operator's own streams,
// waits for it, and returns its exit status so the caller's deferred cleanup still
// runs.
//
// Signals reach the child through the context it was built with: run() installs a
// signal-aware context, so Ctrl-C cancels it and exec cancels the child. The
// cancellation is set to SIGTERM with a grace period rather than exec's default
// SIGKILL, because the broker and the proxy both have something to release when
// asked politely - the broker's tokens live only in its memory.
func runForeground(cmd *exec.Cmd) error {
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	// Unconditionally, not "if unset": exec.CommandContext installs its own Cancel
	// that calls Process.Kill, so a nil check would keep the SIGKILL. A process that
	// has already exited reports ErrProcessDone, which is not a cancellation failure.
	cmd.Cancel = func() error {
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		return nil
	}
	if cmd.WaitDelay == 0 {
		cmd.WaitDelay = 10 * time.Second
	}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitError{code: exitErr.ExitCode()}
		}
		return err
	}
	return nil
}
