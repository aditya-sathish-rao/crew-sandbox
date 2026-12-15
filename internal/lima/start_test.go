package lima

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// A mount requested for an instance that exists without it must be refused, not
// silently dropped. Lima fixes mounts at creation time, so starting an existing
// instance cannot add one, and running the command without the workspace would
// be a quiet lie about what the guest can see.
func TestStartRefusesMountsOnExistingInstance(t *testing.T) {
	for _, status := range []Status{StatusRunning, StatusStopped} {
		g := Guest{
			Name:   "crew-test",
			Mounts: []Mount{{Location: "/tmp/repo", MountPoint: "/tmp/repo"}},
			// A limactl that reports the instance as existing with no mounts.
			Limactl: fakeLimactl(t, string(status)),
		}
		err := g.Start()
		if !errors.Is(err, ErrMountsNotApplied) {
			t.Fatalf("status %q: got %v, want ErrMountsNotApplied", status, err)
		}
	}
}

// A second run of the same workspace must work. The instance already carries the
// mount, so refusing would make every run after the first fail.
func TestStartAcceptsAlreadyAppliedMount(t *testing.T) {
	m := Mount{Location: "/tmp/repo", MountPoint: "/tmp/repo"}
	g := Guest{
		Name:    "crew-test",
		Mounts:  []Mount{m},
		Limactl: fakeLimactl(t, string(StatusRunning), m),
	}
	if err := g.Start(); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
}

// A read-only request is not satisfied by a writable mount: the guest would have
// more access than the operator asked for.
func TestStartRefusesWritableMountWhenReadOnlyRequested(t *testing.T) {
	g := Guest{
		Name:   "crew-test",
		Mounts: []Mount{{Location: "/tmp/repo", MountPoint: "/tmp/repo"}},
		Limactl: fakeLimactl(t, string(StatusRunning), Mount{
			Location: "/tmp/repo", MountPoint: "/tmp/repo", Writable: true,
		}),
	}
	if err := g.Start(); !errors.Is(err, ErrMountsNotApplied) {
		t.Fatalf("got %v, want ErrMountsNotApplied", err)
	}
}

// These are captures of `limactl list --format json` from the limactl 2.1.3 this
// repository's flake provides, trimmed to the fields the parser reads but with the shape
// intact: one bare JSON object per instance on its own line, never an array and never a
// wrapper object.
const (
	limaListOneInstance = `{"name":"crew-sandbox","hostname":"lima-crew-sandbox","status":"Running","dir":"/Users/operator/.lima/crew-sandbox","vmType":"vz","arch":"aarch64","cpus":4,"memory":6442450944,"disk":32212254720,"sshLocalPort":59399,"sshConfigFile":"/Users/operator/.lima/crew-sandbox/ssh.config","hostAgentPID":50383,"driverPID":50383,"config":{"vmType":"vz"},"sshAddress":"127.0.0.1","protected":false,"limaVersion":"v2.1.3","HostOS":"darwin","HostArch":"aarch64","LimaHome":"/Users/operator/.lima","IdentityFile":"/Users/operator/.lima/_config/user"}`

	limaListTwoInstances = limaListOneInstance + "\n" +
		`{"name":"crew-other","hostname":"lima-crew-other","status":"Stopped","dir":"/Users/operator/.lima/crew-other","vmType":"vz","arch":"aarch64","cpus":4,"memory":6442450944,"disk":32212254720,"sshLocalPort":59400,"sshConfigFile":"/Users/operator/.lima/crew-other/ssh.config","hostAgentPID":0,"driverPID":0,"config":{"vmType":"vz"},"sshAddress":"127.0.0.1","protected":false,"limaVersion":"v2.1.3","HostOS":"darwin","HostArch":"aarch64","LimaHome":"/Users/operator/.lima","IdentityFile":"/Users/operator/.lima/_config/user"}`
)

// fakeListLimactl answers `list --format json` with body and exits with code, standing
// in for the capture a real limactl printed.
func fakeListLimactl(t *testing.T, body string, code int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "limactl")
	script := "#!/bin/sh\ncat <<'LIST'\n" + body + "\nLIST\nexit " + strconv.Itoa(code) + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestStatusReadsTheInstanceListLimasPrints pins the parser to the external contract:
// the JSON-lines output captured from the real binary. A parser that expects an array, a
// wrapper object or one object for the whole list fails here instead of in the field,
// where the answer decides whether a guest's disk is destroyed.
func TestStatusReadsTheInstanceListLimasPrints(t *testing.T) {
	for _, tc := range []struct {
		why, body, guest string
		want             Status
	}{
		{"the single instance Lima prints", limaListOneInstance, "crew-sandbox", StatusRunning},
		{"the first of two instances", limaListTwoInstances, "crew-sandbox", StatusRunning},
		{"the second of two instances", limaListTwoInstances, "crew-other", StatusStopped},
	} {
		t.Run(tc.why, func(t *testing.T) {
			g := Guest{Name: tc.guest, Limactl: fakeListLimactl(t, tc.body, 0)}
			got, err := g.Status()
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Status(%s) = %q, want %q", tc.guest, got, tc.want)
			}
		})
	}

	t.Run("an instance absent from the list", func(t *testing.T) {
		g := Guest{Name: "crew-missing", Limactl: fakeListLimactl(t, limaListOneInstance, 0)}
		got, err := g.Status()
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if got != StatusUnknown {
			t.Fatalf("Status = %q, want StatusUnknown for an instance that was never created", got)
		}
	})

	t.Run("a list that is not JSON lines", func(t *testing.T) {
		g := Guest{Name: "crew-sandbox", Limactl: fakeListLimactl(t, "crew-sandbox Running", 0)}
		if _, err := g.Status(); err == nil {
			t.Fatal("Status read output that is not JSON lines as a missing instance")
		}
	})

	t.Run("a list that failed", func(t *testing.T) {
		g := Guest{Name: "crew-sandbox", Limactl: fakeListLimactl(t, "", 1)}
		if _, err := g.Status(); err == nil {
			t.Fatal("Status read a failed list as a missing instance")
		}
	})
}

// TestStatusDoesNotReadAListFailureAsAMissingInstance holds the difference between "I
// could not ask Lima" and "the instance is not there". A caller that decides whether to
// discard a disk on that answer has to fail closed: reading a failed list as a missing
// instance skips the discard for a guest that is still there.
func TestStatusDoesNotReadAListFailureAsAMissingInstance(t *testing.T) {
	dir := t.TempDir()
	binary := filepath.Join(dir, "limactl")
	script := `#!/bin/sh
case "$1" in
  list) echo 'limactl list: permission denied' >&2; exit 1 ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	g := Guest{Name: "crew-test", Limactl: binary}
	if _, err := g.Status(); err == nil {
		t.Fatal("Status reported a missing instance after limactl list failed")
	}
	if err := g.Start(); err == nil {
		t.Fatal("Start created a guest after limactl list failed")
	}
}

// Without mounts, starting an existing instance is a no-op and must not error.
func TestStartWithoutMountsIsIdempotent(t *testing.T) {
	g := Guest{
		Name:    "crew-test",
		Limactl: fakeLimactl(t, string(StatusRunning)),
	}
	if err := g.Start(); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
}
