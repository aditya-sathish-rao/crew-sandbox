package lima

import (
	"os"
	"path/filepath"
	"testing"
)

// fakeShellLimactl writes a limactl that runs the guest argv locally, dropping the
// `sudo -n -u agent` wrapper because the test host has no `agent` user; the wrapper's
// placement is asserted in cmd/crew-sandbox instead.
//
// background selects how the command is started, and that is the point of the fake.
// With false the argv is exec'd, the way a session that hands the command straight to
// the guest behaves. With true it is started in the background and waited for, which
// is what a no-pty session looks like from the host: nothing forwards a signal to it,
// so killing limactl - what a cancelled `run` does - leaves the guest command running.
// Ending that from the host is what the run wrapper's recorded process group is for.
//
// Every pid started in the background is appended to the returned log, so one
// invocation's wrapper and a later invocation's can be told apart.
func fakeShellLimactl(t *testing.T, background bool) (binary, pidLog string) {
	t.Helper()
	dir := t.TempDir()
	binary = filepath.Join(dir, "limactl")
	pidLog = filepath.Join(dir, "guest-pids.log")
	body := `    exec "$@"
`
	if background {
		body = `    "$@" &
    printf '%s\n' "$!" >> "` + pidLog + `"
    wait "$!"
    exit $?
`
	}
	script := `#!/bin/sh
case "$1" in
  shell)
    while [ "$#" -gt 0 ]; do case "$1" in --) shift; break ;; *) shift ;; esac; done
    if [ "$1" = "sudo" ]; then
      while [ "$#" -gt 0 ]; do case "$1" in --) shift; break ;; *) shift ;; esac; done
    fi
` + body + `    ;;
  *) echo "fake limactl: unexpected subcommand $1" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, pidLog
}

// fakeLimactl writes a shell script that answers `list --format json` with an
// instance of the given status, one JSON object on one line as Lima does,
// `list <name> --json` with the given mounts, and fails every other subcommand. It
// lets the lifecycle logic be tested without a VM.
func fakeLimactl(t *testing.T, status string, mounts ...Mount) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "limactl")

	// The sizes are the embedded definition's, as a guest created from it reports
	// them: 4 cpus, 6GiB of memory, 30GiB of disk, in bytes.
	json := `{"name":"crew-test","status":"` + status + `","cpus":4,"memory":6442450944,"disk":32212254720,"config":{"mounts":[`
	for i, m := range mounts {
		if i > 0 {
			json += ","
		}
		writable := "false"
		if m.Writable {
			writable = "true"
		}
		json += `{"location":"` + m.Location + `","mountPoint":"` + m.MountPoint + `","writable":` + writable + `}`
	}
	json += `]}}`

	script := `#!/bin/sh
case "$1" in
  list)
    case "$2" in
      --format) printf '%s\n' '` + json + `' ;;
      *)
        case "$3" in
          --json) printf '%s\n' '` + json + `' ;;
          *) printf '%s\n' "` + status + `" ;;
        esac
        ;;
    esac
    ;;
  *) echo "unexpected subcommand: $1" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}
