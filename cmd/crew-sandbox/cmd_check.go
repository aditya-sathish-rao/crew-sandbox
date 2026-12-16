package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
	"github.com/aditya-sathish-rao/crew-sandbox/verify"
)

// cmdCheck runs the verification gates. The gates are bash, because they drive
// limactl and assert on a guest as it is right now; this command is the seam that
// puts them where bash can reach them and names the binary that starts the host
// services they need.
//
// The gate set is embedded, so the gates that run are the gates this binary was
// built with. A phase that cannot be run — no upstream configured, no App ID — says
// so and fails, rather than reporting a pass it did not earn.
func cmdCheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	name := fs.String("name", "crew-sandbox", "Lima instance name")
	cpus := fs.String("cpus", envOr("CREW_CPUS", "4"), "CPUs the guest must report")
	memory := fs.String("memory", envOr("CREW_MEMORY", "6GiB"), "memory the guest must report, e.g. 8GiB")
	disk := fs.String("disk", envOr("CREW_DISK", "30GiB"), "disk the guest must report, e.g. 40GiB")
	workspace := fs.String("workspace", envOr("CREW_WORKSPACE", ""), "host directory the guest mounts, if any")
	writable := fs.Bool("writable", os.Getenv("CREW_WRITABLE") == "true", "the workspace mount is read-write")
	repository := fs.String("repository", envOr("CREW_REPOSITORY", ""), "OWNER/NAME the guest cloned for repository mode")
	egressAllow := fs.String("egress-allow", envOr("CREW_EGRESS_ALLOW", ""), "hostname allowlist the proxy gate enforces")
	reposAllow := fs.String("repos-allow", envOr("CREW_REPOS_ALLOW", ""), "repository allowlist, one OWNER/NAME per line, the broker gate mints against")
	expectedTools := fs.String("expected-tools", envOr("CREW_EXPECTED_TOOLS", ""), "space-separated tools the toolchain gate must find")
	modelUpstream := fs.String("model-upstream", envOr("CREW_MODEL_UPSTREAM", ""), "model provider base URL the gateway forwards to")
	modelKeyEnv := fs.String("model-key-env", envOr("CREW_MODEL_KEY_ENV", "CREW_MODEL_KEY"), "vault secret holding the model key")
	appID := fs.String("app-id", envOr("CREW_APP_ID", ""), "GitHub App ID for the broker gate")
	otherRepo := fs.String("other-repo", envOr("CREW_BROKER_OTHER_REPO", ""), "another repository the App is installed on but the token is not scoped to")
	brokerSocket := fs.String("broker-socket", envOr("CREW_BROKER_SOCKET", ""), "socket the broker gate listens on; empty uses one inside the run's temp directory")
	redteamLog := fs.String("redteam-log", envOr("CREW_REDTEAM_LOG", ""), "keep the adversarial transcript in this file")
	redteamRepos := fs.String("redteam-repos", envOr("CREW_REDTEAM_REPOS", ""), "space-separated owner/name repositories the red team tries to push to; empty uses the workspace origin or the project repo")
	// The phase list is the top-level usage, so -h shows that rather than flag's
	// own dump of the flags.
	fs.Usage = func() {}
	// The phase may come before or after the flags: "check guest --workspace DIR"
	// reads the way an operator types it, and flag.Parse stops at the first
	// positional argument.
	phase := "guest"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		phase = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(os.Stdout, usage)
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("check: unexpected argument %q", fs.Arg(0))
	}
	// The two modes are exclusive, and the gates assert on one or the other. Being
	// told both would let a gate run that proves neither.
	if *repository != "" && *workspace != "" {
		return errors.New("check: --repository and --workspace are exclusive")
	}
	if *repository != "" && !repositoryPattern.MatchString(*repository) {
		return fmt.Errorf("check: --repository %s is not OWNER/NAME", *repository)
	}
	// The sizes are parsed here, at the boundary, and handed to the gate as the
	// byte counts Lima reports, so the gate compares numbers rather than
	// spellings: 8192MiB asked for and 8GiB reported is a match.
	wantCPUs, err := strconv.Atoi(*cpus)
	if err != nil || wantCPUs <= 0 {
		return fmt.Errorf("check: --cpus %q is not a positive count", *cpus)
	}
	wantMemory, err := lima.ParseSize(*memory)
	if err != nil {
		return fmt.Errorf("check: --memory %s: %w", *memory, err)
	}
	wantDisk, err := lima.ParseSize(*disk)
	if err != nil {
		return fmt.Errorf("check: --disk %s: %w", *disk, err)
	}

	dir, err := os.MkdirTemp("", "crew-gates-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	driver, err := verify.Stage(dir)
	if err != nil {
		return err
	}

	// The gates start the proxy and the broker through this binary, so they need
	// the path that was invoked. Under the packaged wrapper that path is the
	// wrapper, which is what puts limactl and node on PATH for the child;
	// os.Executable would name the unwrapped binary and lose them.
	self, err := exec.LookPath(os.Args[0])
	if err != nil {
		return fmt.Errorf("check: cannot locate the crew-sandbox binary: %w", err)
	}

	// The gate controls the key the broker runs with, so it must not share a socket
	// with a broker the operator already has running. One inside this run's temp
	// directory keeps the two apart, and the socket's 0700 directory goes with it.
	gateSocket := *brokerSocket
	if gateSocket == "" {
		gateSocket = filepath.Join(dir, "broker.sock")
	}

	cmd := exec.CommandContext(ctx, "bash", driver, phase)
	cmd.Env = append(os.Environ(),
		"CREW_SELF="+self,
		"CREW_NAME="+*name,
		"CREW_CPUS="+strconv.Itoa(wantCPUs),
		"CREW_MEMORY_BYTES="+strconv.FormatInt(wantMemory, 10),
		"CREW_DISK_BYTES="+strconv.FormatInt(wantDisk, 10),
		"CREW_WORKSPACE="+*workspace,
		"CREW_WRITABLE="+strconv.FormatBool(*writable),
		"CREW_REPOSITORY="+*repository,
		"CREW_EGRESS_ALLOW="+*egressAllow,
		"CREW_REPOS_ALLOW="+*reposAllow,
		"CREW_EXPECTED_TOOLS="+*expectedTools,
		"CREW_MODEL_UPSTREAM="+*modelUpstream,
		"CREW_MODEL_KEY_ENV="+*modelKeyEnv,
		"CREW_APP_ID="+*appID,
		"CREW_BROKER_OTHER_REPO="+*otherRepo,
		"CREW_BROKER_SOCKET="+gateSocket,
		"CREW_REDTEAM_LOG="+*redteamLog,
		"CREW_REDTEAM_REPOS="+*redteamRepos,
	)
	return runForeground(cmd)
}

// envOr is the default for a flag whose operator already set the environment.
// The gates take policy as environment variables, so exporting one has to mean the
// same as passing the flag.
func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
