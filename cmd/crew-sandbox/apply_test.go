package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stubNix puts a `nix` on PATH that records its argv and succeeds, and a HOME
// seeded as an activated guest home: the pi files home-manager's switch must
// have produced, and a git identity. The fake limactl runs guest commands
// locally (dropping the sudo wrapper), so apply's contract - the argv handed to
// nix, run twice to prove it converges - is observable without a VM.
func stubNix(t *testing.T) (nixLog, home string) {
	t.Helper()
	dir := t.TempDir()
	nixLog = filepath.Join(dir, "nix.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FM_FAKE_NIX_LOG\"\n"
	nixPath := filepath.Join(dir, "nix")
	if err := os.WriteFile(nixPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// A stub git for the same reason: apply's verification runs `git config` in
	// a login shell, and the store git under a sandbox login shell is not a
	// reliable reader of the seeded home (it passed on a developer machine,
	// where /usr/bin/git masks the difference). The stub answers the two reads
	// verification makes from $HOME/.gitconfig, which is exactly the seeded
	// state; the guest gate exercises real git in a real guest.
	gitScript := "#!/bin/sh\n" +
		"case \"$1 $2\" in\n" +
		"  'config user.name') sed -n 's/.*name = //p' \"$HOME/.gitconfig\" 2>/dev/null | head -n 1 ;;\n" +
		"  'config user.email') sed -n 's/.*email = //p' \"$HOME/.gitconfig\" 2>/dev/null | head -n 1 ;;\n" +
		"  *) echo \"stub git: unexpected argv: $*\" >&2; exit 1 ;;\n" +
		"esac\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(gitScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FM_FAKE_NIX_LOG", nixLog)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	home = t.TempDir()
	for _, file := range []string{".pi/agent/models.json", ".pi/agent/settings.json"} {
		p := filepath.Join(home, file)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitconfig := "[user]\n\tname = crew agent\n\temail = agent@crew-sandbox.invalid\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(gitconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	// A login shell resets PATH from the host profile - in the nix sandbox that
	// drops the store git the verification reads. The guest's .profile is what
	// puts nix there (home-manager's environment snippet prepends without
	// discarding). Mirror that here: bake the process PATH in, stub first.
	profile := "export PATH=\"" + dir + ":" + os.Getenv("PATH") + "\"\n"
	if err := os.WriteFile(filepath.Join(home, ".profile"), []byte(profile), 0o644); err != nil {
		t.Fatal(err)
	}
	return nixLog, home
}

func TestApplySwitchesTheConsumerFlakeAndVerifiesItLanded(t *testing.T) {
	fakeLimactl(t, "")
	nixLog, _ := stubNix(t)

	args := []string{"apply", "--flake", "github:example/fleet#agent@aarch64-linux"}
	if err := run(args); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// Idempotent: a second apply converges on the same generation rather than
	// failing on whatever the first left behind.
	if err := run(args); err != nil {
		t.Fatalf("apply twice: %v", err)
	}

	logged, err := os.ReadFile(nixLog)
	if err != nil {
		t.Fatal(err)
	}
	want := "run github:nix-community/home-manager/release-26.05 -- switch -b backup --flake github:example/fleet#agent@aarch64-linux"
	lines := strings.Split(strings.TrimSpace(string(logged)), "\n")
	if len(lines) != 2 || lines[0] != want {
		t.Fatalf("nix invocations = %q, want two of %q", logged, want)
	}
}

func TestApplyRefusesAGuestWithAMountItDidNotAskFor(t *testing.T) {
	// Apply fetches and activates a remote flake as agent; doing that inside a
	// guest that retains a persistent writable host mount (created by an
	// earlier `up --workspace DIR --writable`) would run activation with a
	// host-code-execution path open and no opt-in. Apply enforces the same
	// mount check run/up enforce, so it refuses before nix runs.
	fakeLimactl(t, `{"location":"/tmp/leak","mountPoint":"/tmp/leak","writable":true}`)
	nixLog, _ := stubNix(t)

	err := run([]string{"apply", "--flake", "github:example/fleet#agent@aarch64-linux"})
	if err == nil {
		t.Fatal("apply succeeded inside a guest carrying a writable mount it did not ask for")
	}
	if !strings.Contains(err.Error(), "mounts cannot be added") {
		t.Fatalf("apply error = %v, want the mount refusal", err)
	}
	if _, statErr := os.Stat(nixLog); !os.IsNotExist(statErr) {
		t.Fatalf("a refused apply still reached nix in the guest (log stat err = %v)", statErr)
	}
}

func TestApplyFailsWhenTheSwitchDidNotLand(t *testing.T) {
	// A flake that exits 0 without importing the guest module produces none of
	// the files activation owes the guest. Apply must say so, not report a
	// success the model gate will contradict later.
	fakeLimactl(t, "")
	nixLog, home := stubNix(t)
	if err := os.RemoveAll(filepath.Join(home, ".pi")); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"apply", "--flake", "github:example/not-a-guest#agent@aarch64-linux"})
	if err == nil {
		t.Fatal("apply succeeded against a guest with no activated configuration")
	}
	_ = nixLog
}

func TestApplyFailsWhenTheGuestHasNoGitIdentity(t *testing.T) {
	fakeLimactl(t, "")
	_, home := stubNix(t)
	if err := os.Remove(filepath.Join(home, ".gitconfig")); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"apply", "--flake", "github:example/fleet#agent@aarch64-linux"})
	if err == nil {
		t.Fatal("apply succeeded against a guest with no git identity")
	}
}

func TestApplyRefusesAnUnusableFlakeRefBeforeTouchingTheGuest(t *testing.T) {
	fakeLimactl(t, "")
	nixLog, _ := stubNix(t)

	for _, ref := range []string{"", "github:x/y; rm -rf /", "-flake", "github:x/y with space"} {
		err := run([]string{"apply", "--flake", ref})
		if err == nil {
			t.Fatalf("apply --flake %q succeeded", ref)
		}
	}
	if _, err := os.Stat(nixLog); !os.IsNotExist(err) {
		t.Fatalf("a refused ref still reached nix in the guest (log stat err = %v)", err)
	}
}

func TestApplyExpectedToolsMustResolveUnderTheStore(t *testing.T) {
	fakeLimactl(t, "")
	_, home := stubNix(t)
	_ = home

	// A tool that is not on PATH at all must fail the verification, paired with
	// the passing case below so the check is not vacuous.
	err := run([]string{"apply", "--flake", "github:example/fleet#agent@aarch64-linux", "--expected-tools", "crew-tool-that-does-not-exist"})
	if err == nil {
		t.Fatal("apply succeeded with an expected tool missing from the guest")
	}

	// A tool whose realpath is under /nix/store - the shape a fleet package
	// has in the guest - passes.
	// The stub nix shadows any real one on PATH, so name the system profile's
	// nix directly: it resolves under /nix/store on this class of host.
	nixBin := "/nix/var/nix/profiles/default/bin/nix"
	if _, err := os.Stat(nixBin); err != nil {
		t.Skipf("no system nix to borrow a store path from: %v", err)
	}
	real, err := filepath.EvalSymlinks(nixBin)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(real, "/nix/store/") {
		t.Skipf("host nix does not resolve under /nix/store (%s)", real)
	}
	toolLink := filepath.Join(t.TempDir(), "herdr")
	if err := os.Symlink(real, toolLink); err != nil {
		t.Fatal(err)
	}
	// The login shell reads $HOME/.profile, not this process's PATH edits.
	f, err := os.OpenFile(filepath.Join(home, ".profile"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("export PATH=\"" + filepath.Dir(toolLink) + ":$PATH\"\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"apply", "--flake", "github:example/fleet#agent@aarch64-linux", "--expected-tools", "herdr"}); err != nil {
		t.Fatalf("apply with a store-resident expected tool: %v", err)
	}
}
