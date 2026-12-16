package lima

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	cases := []struct {
		in   string
		want int64
	}{
		{"6GiB", 6442450944},
		{"30GiB", 32212254720},
		{"8GiB", 8589934592},
		{"512MiB", 536870912},
		{"1024KiB", 1048576},
		{"4096", 4096},
		{"4096B", 4096},
		{"2GB", 2000000000},
		{"6gib", 6442450944},
		{" 8GiB ", 8589934592},
	}
	for _, c := range cases {
		got, err := ParseSize(c.in)
		if err != nil {
			t.Errorf("ParseSize(%q): %v", c.in, err)
		} else if got != c.want {
			t.Errorf("ParseSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"", "lots", "8G", "1.5GiB", "0GiB", "-1GiB", "GiB", "8 GiB"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) succeeded, want error", bad)
		}
	}
}

func TestFormatSizeRoundTrips(t *testing.T) {
	for _, n := range []int64{6442450944, 32212254720, 536870912, 1048576, 4096, 2000000000} {
		got, err := ParseSize(FormatSize(n))
		if err != nil || got != n {
			t.Errorf("FormatSize(%d) = %q, parses to %d (%v)", n, FormatSize(n), got, err)
		}
	}
	if got := FormatSize(6442450944); got != "6GiB" {
		t.Fatalf("FormatSize(6GiB in bytes) = %q, want 6GiB", got)
	}
}

// fakeSizeCreatingLimactl reports the instance missing, records every argv, and
// succeeds: what creation asked Lima for is the observable behaviour.
func fakeSizeCreatingLimactl(t *testing.T) (binary, logPath string) {
	t.Helper()
	dir := t.TempDir()
	binary = filepath.Join(dir, "limactl")
	logPath = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + logPath + `"
case "$1" in
  list)
    case "$2" in
      --format) printf '' ;;
      *) exit 1 ;;
    esac
    ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, logPath
}

func TestCreateAppliesRequestedSizes(t *testing.T) {
	binary, logPath := fakeSizeCreatingLimactl(t)
	g := Guest{
		Name: "crew-test", Limactl: binary,
		CPUs: 8, MemoryBytes: 8 * 1024 * 1024 * 1024, DiskBytes: 40 * 1024 * 1024 * 1024,
	}
	if err := g.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".cpus = 8", ".memory = 8GiB", ".disk = 40GiB"} {
		// The create argv carries each override as `--set <expr>`; the log joins
		// argv with spaces, so the expression appears verbatim.
		if !strings.Contains(string(logged), "--set "+want) {
			t.Errorf("create was not asked for %q:\n%s", want, logged)
		}
	}
}

func TestCreateDefaultsReproduceTodaysSizes(t *testing.T) {
	binary, logPath := fakeSizeCreatingLimactl(t)
	g := Guest{Name: "crew-test", Limactl: binary}
	if err := g.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	logged, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{".cpus = 4", ".memory = 6GiB", ".disk = 30GiB"} {
		if !strings.Contains(string(logged), "--set "+want) {
			t.Errorf("default create was not asked for %q:\n%s", want, logged)
		}
	}
}

// A size asked for on an existing instance cannot be applied - a disk cannot be
// shrunk or grown without a recreate - so Start must refuse and name the
// remedy, for each of the three sizes.
func TestStartRefusesChangedSizesOnExistingInstance(t *testing.T) {
	cases := []struct {
		name string
		g    Guest
	}{
		{"cpus", Guest{CPUs: 8}},
		{"memory", Guest{MemoryBytes: 8589934592}},
		{"disk grows", Guest{DiskBytes: 42949672960}},
		{"disk shrinks", Guest{DiskBytes: 10737418240}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g := c.g
			g.Name = "crew-test"
			// The fake reports the embedded definition's sizes (4, 6GiB, 30GiB).
			g.Limactl = fakeLimactl(t, string(StatusRunning))
			err := g.Start()
			if !errors.Is(err, ErrSizesNotApplied) {
				t.Fatalf("got %v, want ErrSizesNotApplied", err)
			}
			if !strings.Contains(err.Error(), "destroy then up") {
				t.Fatalf("error does not name the remedy: %v", err)
			}
		})
	}
	for _, status := range []Status{StatusStopped} {
		g := Guest{Name: "crew-test", CPUs: 8, Limactl: fakeLimactl(t, string(status))}
		if err := g.Start(); !errors.Is(err, ErrSizesNotApplied) {
			t.Fatalf("stopped instance: got %v, want ErrSizesNotApplied", err)
		}
	}
}

// Asking for the sizes the instance already has is a repeat, not a change, and
// must start it.
func TestStartAcceptsSizesTheInstanceAlreadyHas(t *testing.T) {
	g := Guest{
		Name: "crew-test", Limactl: fakeLimactl(t, string(StatusRunning)),
		CPUs: 4, MemoryBytes: 6442450944, DiskBytes: 32212254720,
	}
	if err := g.Start(); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
}

// A run that asks for nothing keeps whatever Lima recorded at creation, even
// when that is not the default: the recorded sizes are the request's answer,
// not a drift to correct back to 4/6/30.
func TestStartAskingForNothingKeepsTheRecordedSizes(t *testing.T) {
	body := `{"name":"crew-test","status":"Running","cpus":8,"memory":8589934592,"disk":42949672960}`
	g := Guest{Name: "crew-test", Limactl: fakeListLimactl(t, body, 0)}
	if err := g.Start(); err != nil {
		t.Fatalf("got %v, want nil", err)
	}
	sizes, found, err := g.InstanceSizes()
	if err != nil || !found {
		t.Fatalf("InstanceSizes: found=%v err=%v", found, err)
	}
	if sizes != (Sizes{CPUs: 8, MemoryBytes: 8589934592, DiskBytes: 42949672960}) {
		t.Fatalf("InstanceSizes = %+v, want the recorded 8/8GiB/40GiB", sizes)
	}
}

func TestInstanceSizesReportsAMissingInstance(t *testing.T) {
	g := Guest{Name: "crew-missing", Limactl: fakeListLimactl(t, limaListOneInstance, 0)}
	if _, found, err := g.InstanceSizes(); err != nil || found {
		t.Fatalf("found=%v err=%v, want not found", found, err)
	}
}
