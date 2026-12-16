package main

// crew-sandbox apply: make the guest configuration land, rather than leaving the
// operator to run home-manager by hand inside the guest.
//
// This repository carries no fleet and no flake of its own to switch to - the
// consumer's flake names those (see examples/consumer) - so --flake REF is
// required and is this command's whole input. What apply adds over the manual
// `attach -- nix run ... switch --flake ...` is the three things a hand-run gets
// silently wrong: it starts the guest itself, it passes `-b backup` so a fresh
// guest's stock files do not refuse the switch, and it reads the result back
// (the pi files activation must have produced, a git identity that resolves,
// and any tools the operator named resolving under the Nix store) before
// reporting success. Re-running converges to the same generation; that is the
// idempotency home-manager switch already provides, and apply keeps it.

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
)

// defaultHomeManagerRef is the home-manager CLI apply runs in the guest. It is
// the same pin flake.nix's home-manager input names, so the CLI that activates
// a generation is the release the guest configuration was evaluated against.
const defaultHomeManagerRef = "github:nix-community/home-manager/release-26.05"

// validFlakeRef is the boundary rule for --flake and --home-manager. A flake
// reference reaches a guest login shell, so a character with shell meaning has
// no business in one; a legitimate ref (github:OWNER/REPO#attr@system,
// path:/dir#attr, git+https://host/repo?rev=x) needs none of them. A leading
// '-' is refused too: nix would read it as a flag rather than the ref handed to
// it.
func validFlakeRef(ref string) bool {
	if ref == "" || strings.HasPrefix(ref, "-") {
		return false
	}
	return !strings.ContainsAny(ref, " \t\r\n'\"`$;|&<>()\\")
}

// toolPattern is what a tool name may be. The name reaches a guest shell's
// command -v and the expected-tools verification, so it is a bare word.
var toolPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// shellQuote renders s as one shell word, for the login-shell command apply
// builds. Validated refs and tool names need no quoting; this is what keeps a
// future caller that skips validation from becoming a shell injection.
func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	if strings.IndexAny(s, " \t\r\n'\"`$;|&<>()\\!*?[]{}~#") == -1 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellJoin(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		quoted[i] = shellQuote(arg)
	}
	return strings.Join(quoted, " ")
}

// loginArgv wraps argv in a guest login shell. Apply needs the login profile -
// the proxy variables from /etc/profile.d and nix on PATH from the agent's
// profile - which a bare limactl shell (Run/RunIO) does not source. Attach uses
// a login shell for the same reason; apply is the scripted form of that path.
func loginArgv(argv []string) []string {
	return []string{"bash", "-lc", shellJoin(argv)}
}

func cmdApply(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("apply", flag.ContinueOnError)
	name := fs.String("name", "crew-sandbox", "Lima instance name")
	flakeRef := fs.String("flake", "", "consumer flake reference to switch to inside the guest, e.g. github:OWNER/REPO#agent@aarch64-linux")
	homeManager := fs.String("home-manager", defaultHomeManagerRef, "home-manager flake reference providing the switch CLI")
	expectedTools := fs.String("expected-tools", "", "space-separated tools that must resolve under /nix/store after the switch")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("apply: unexpected argument %q", fs.Arg(0))
	}
	// Validate at the boundary, before the guest is touched: a ref that fails
	// here must fail with the guest exactly as it was.
	if !validFlakeRef(*flakeRef) {
		return fmt.Errorf("apply: --flake %q is not a usable flake reference; name the consumer's guest configuration, e.g. --flake github:OWNER/REPO#agent@aarch64-linux", *flakeRef)
	}
	if !validFlakeRef(*homeManager) {
		return fmt.Errorf("apply: --home-manager %q is not a usable flake reference", *homeManager)
	}
	tools := strings.Fields(*expectedTools)
	for _, tool := range tools {
		if !toolPattern.MatchString(tool) {
			return fmt.Errorf("apply: --expected-tools %q is not a tool name", tool)
		}
	}

	// Switching the generation under a resident task would change the tools and
	// profile that task is running, so apply takes the same lock run, down and
	// destroy take.
	lock, err := lockGuest("apply", *name)
	if err != nil {
		return err
	}
	defer releaseGuest(lock)

	g := lima.Guest{Name: *name}
	// Start, not StartForAttach: apply is scripted activation like run/up, not
	// the operator's interactive session, so it enforces the mount check those
	// commands enforce. A guest created with a persistent (especially writable)
	// host mount must refuse here rather than fetch and activate a flake inside
	// it without the mount opt-in that created the mount.
	if err := g.Start(); err != nil {
		return err
	}

	argv := loginArgv([]string{"nix", "run", *homeManager, "--", "switch", "-b", "backup", "--flake", *flakeRef})
	if err := g.RunIO(ctx, argv, "", os.Stdin, os.Stdout, os.Stderr); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitError{code: exitErr.ExitCode()}
		}
		return fmt.Errorf("apply: switching %s in the guest failed: %w", *flakeRef, err)
	}

	// A switch that exits 0 but activates a flake without this repository's
	// guest module has landed nothing the boundary depends on. Read the
	// activation back before calling it applied.
	report, err := verifyApplied(g, tools, *flakeRef)
	fmt.Print(report)
	if err != nil {
		return err
	}
	fmt.Printf("crew-sandbox: applied %s to %s\n", *flakeRef, *name)
	return nil
}

// verifyApplied reads back what a switch must have produced, in a guest login
// shell as the agent account: the pi configuration files, a resolving git
// identity, and each expected tool under the Nix store. It returns the guest's
// own report lines so the operator sees the evidence, not only the verdict.
//
// Existence, not freshness: it does not compare generation identities, so on
// an already-applied guest a switch that produces nothing still passes because
// the previous generation's files remain - the same limitation SECURITY.md
// states for the gates.
func verifyApplied(g lima.Guest, tools []string, flakeRef string) (string, error) {
	var b strings.Builder
	b.WriteString("fail=0\n")
	for _, file := range []string{"$HOME/.pi/agent/models.json", "$HOME/.pi/agent/settings.json"} {
		// Double-quoted, not shellQuote'd: $HOME must expand in the guest, and a
		// single-quoted $HOME would test for a literal directory by that name.
		quoted := "\"" + file + "\""
		fmt.Fprintf(&b, "if [ -f %s ]; then echo \"ok %s\"; else echo \"missing %s\"; fail=1; fi\n", quoted, file, file)
	}
	b.WriteString("id_name=$(git config user.name 2>/dev/null || true)\n")
	b.WriteString("id_email=$(git config user.email 2>/dev/null || true)\n")
	b.WriteString("if [ -n \"$id_name\" ] && [ -n \"$id_email\" ]; then echo \"ok git identity $id_name <$id_email>\"; else echo \"missing git identity\"; fail=1; fi\n")
	for _, tool := range tools {
		fmt.Fprintf(&b, "resolved=$(readlink -f \"$(command -v %s 2>/dev/null)\" 2>/dev/null || true)\n", shellQuote(tool))
		fmt.Fprintf(&b, "case \"$resolved\" in /nix/store/*) echo \"ok %s $resolved\" ;; *) echo \"tool %s does not resolve under /nix/store (got ${resolved:-nothing})\"; fail=1 ;; esac\n", shellQuote(tool), tool)
	}
	b.WriteString("exit \"$fail\"\n")

	out, err := g.Run([]string{"bash", "-lc", b.String()}, "")
	report := out
	if !strings.HasSuffix(report, "\n") && report != "" {
		report += "\n"
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return report, fmt.Errorf("apply: %s switched but the guest does not show it landed (see above); a flake that does not import homeManagerModules.default produces none of this", flakeRef)
		}
		return report, fmt.Errorf("apply: could not verify the switch in the guest: %w", err)
	}
	return report, nil
}
