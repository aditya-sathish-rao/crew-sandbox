package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"github.com/aditya-sathish-rao/crew-sandbox/internal/lima"
	"github.com/aditya-sathish-rao/crew-sandbox/internal/workspace"
)

// guestFlags are the flags shared by every command that touches the VM.
type guestFlags struct {
	name      string
	workspace string
	writable  bool
	workdir   string
	// cpus, memoryBytes and diskBytes are what this run asked for; zero asked
	// for nothing, which is not the same as asking for the default (see
	// lima.Guest).
	cpus        int
	memoryBytes int64
	diskBytes   int64
}

// cpuFlag and byteSizeFlag are the --cpus/--memory/--disk flags. They parse at
// the CLI boundary - a positive count, and a size in bytes - so a guest is
// never asked for a size this tool could not read back from Lima.
type cpuFlag struct{ target *int }

func (f cpuFlag) String() string {
	if f.target == nil || *f.target == 0 {
		return ""
	}
	return strconv.Itoa(*f.target)
}

func (f cpuFlag) Set(value string) error {
	n, err := strconv.Atoi(value)
	if err != nil || n <= 0 {
		return fmt.Errorf("--cpus %q is not a positive count", value)
	}
	*f.target = n
	return nil
}

type byteSizeFlag struct{ target *int64 }

func (f byteSizeFlag) String() string {
	if f.target == nil || *f.target == 0 {
		return ""
	}
	return lima.FormatSize(*f.target)
}

func (f byteSizeFlag) Set(value string) error {
	bytes, err := lima.ParseSize(value)
	if err != nil {
		return fmt.Errorf("--memory/--disk %s: %w", value, err)
	}
	*f.target = bytes
	return nil
}

// bindSizes binds the creation-time size flags. Only up and run bind them:
// down, destroy, status and attach size nothing, and accepting the flags there
// would suggest a resize they cannot perform.
func (f *guestFlags) bindSizes(fs *flag.FlagSet) {
	fs.Var(cpuFlag{&f.cpus}, "cpus", "guest CPUs at creation (default 4)")
	fs.Var(byteSizeFlag{&f.memoryBytes}, "memory", "guest memory at creation, e.g. 8GiB (default 6GiB)")
	fs.Var(byteSizeFlag{&f.diskBytes}, "disk", "guest disk at creation, e.g. 40GiB (default 30GiB)")
}

func (f *guestFlags) bind(fs *flag.FlagSet) {
	fs.StringVar(&f.name, "name", "crew-sandbox", "Lima instance name")
	fs.StringVar(&f.workspace, "workspace", "", "host directory to expose to the guest")
	fs.BoolVar(&f.writable, "writable", false, "expose the workspace read-write")
	fs.StringVar(&f.workdir, "workdir", "", "directory inside the guest to run in")
}

// guest builds the Lima handle from the flags. The workspace mount and the
// requested sizes are the per-run variations; everything else comes from the
// embedded definition.
func (f *guestFlags) guest() (lima.Guest, error) {
	g := lima.Guest{
		Name:        f.name,
		CPUs:        f.cpus,
		MemoryBytes: f.memoryBytes,
		DiskBytes:   f.diskBytes,
	}
	if f.workspace == "" {
		return g, nil
	}
	abs, err := filepath.Abs(f.workspace)
	if err != nil {
		return g, err
	}
	// Resolve before validating. A textual check on the path as typed is defeated
	// by one symlink: `--workspace ./innocent` pointing at the home directory would
	// pass every string comparison and mount the home directory.
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return g, fmt.Errorf("workspace %s: %w", f.workspace, err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return g, fmt.Errorf("workspace %s: %w", resolved, err)
	}
	if !info.IsDir() {
		return g, fmt.Errorf("workspace %s is not a directory", resolved)
	}
	if err := workspace.Check(resolved); err != nil {
		return g, err
	}
	// The mount uses the resolved path, so what the guest mounts is the directory
	// that was checked rather than a link that could be repointed afterwards. The
	// mount point mirrors it so a command's arguments mean the same on both sides.
	g.Mounts = []lima.Mount{{
		Location:   resolved,
		MountPoint: resolved,
		Writable:   f.writable,
	}}
	return g, nil
}
