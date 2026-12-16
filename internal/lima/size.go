package lima

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// The sizes a guest is created with when a run asks for none. These are the values
// the embedded definition has always carried, so a request-free creation, and a
// `check` told nothing, mean exactly what they meant before sizes were flags.
const (
	DefaultCPUs        = 4
	DefaultMemoryBytes = int64(6) * 1024 * 1024 * 1024
	DefaultDiskBytes   = int64(30) * 1024 * 1024 * 1024
)

// Sizes is one guest's cpus, memory and disk, in the units Lima reports them:
// a count and two byte counts.
type Sizes struct {
	CPUs        int
	MemoryBytes int64
	DiskBytes   int64
}

// ErrSizesNotApplied is returned when a size was requested for an instance that
// already exists with a different one. Lima fixes a disk at creation - it cannot
// shrink a disk, and growing one needs a recreate - and cpus and memory are held
// to the same creation-time rule here, so every size change is a recreate.
// Silently starting the instance at its old sizes would run the command on a
// guest other than the one asked for, which is worse than refusing.
var ErrSizesNotApplied = errors.New("guest sizes cannot be changed on an existing instance")

func (g Guest) requestedSizes() Sizes {
	return Sizes{CPUs: g.CPUs, MemoryBytes: g.MemoryBytes, DiskBytes: g.DiskBytes}
}

func (s Sizes) anyRequested() bool {
	return s.CPUs != 0 || s.MemoryBytes != 0 || s.DiskBytes != 0
}

func (s Sizes) validate() error {
	switch {
	case s.CPUs < 0:
		return fmt.Errorf("cpus %d is negative", s.CPUs)
	case s.MemoryBytes < 0:
		return fmt.Errorf("memory %s is negative", FormatSize(s.MemoryBytes))
	case s.DiskBytes < 0:
		return fmt.Errorf("disk %s is negative", FormatSize(s.DiskBytes))
	}
	return nil
}

// effectiveSizes is what a newly created instance gets: what was asked for, and
// the defaults for what was not.
func (g Guest) effectiveSizes() Sizes {
	s := g.requestedSizes()
	if s.CPUs == 0 {
		s.CPUs = DefaultCPUs
	}
	if s.MemoryBytes == 0 {
		s.MemoryBytes = DefaultMemoryBytes
	}
	if s.DiskBytes == 0 {
		s.DiskBytes = DefaultDiskBytes
	}
	return s
}

// sizeOverrides renders the effective sizes as limactl --set expressions, the
// same mechanism mountOverride uses: the embedded definition stays the single
// source of truth and the per-run sizes are visibly applied over it.
func (g Guest) sizeOverrides() []string {
	s := g.effectiveSizes()
	return []string{
		fmt.Sprintf(".cpus = %d", s.CPUs),
		fmt.Sprintf(".memory = %s", yqString(FormatSize(s.MemoryBytes))),
		fmt.Sprintf(".disk = %s", yqString(FormatSize(s.DiskBytes))),
	}
}

// InstanceSizes reports the sizes Lima recorded for this instance. found is
// false, with no error, when there is no such instance - the same distinction
// Status draws between "not created yet" and "could not ask".
func (g Guest) InstanceSizes() (Sizes, bool, error) {
	info, found, err := g.instance()
	if err != nil || !found {
		return Sizes{}, false, err
	}
	return Sizes{CPUs: info.CPUs, MemoryBytes: info.Memory, DiskBytes: info.Disk}, true, nil
}

// sizeMismatch describes each requested size an existing instance does not have,
// or "" when every requested size matches. Only asked-about sizes are compared:
// an unasked one is the instance's recorded business (see requestedSizes).
func sizeMismatch(want, have Sizes) string {
	var parts []string
	if want.CPUs != 0 && want.CPUs != have.CPUs {
		parts = append(parts, fmt.Sprintf("cpus: asked for %d, the instance was created with %d", want.CPUs, have.CPUs))
	}
	if want.MemoryBytes != 0 && want.MemoryBytes != have.MemoryBytes {
		parts = append(parts, fmt.Sprintf("memory: asked for %s, the instance was created with %s", FormatSize(want.MemoryBytes), FormatSize(have.MemoryBytes)))
	}
	if want.DiskBytes != 0 && want.DiskBytes != have.DiskBytes {
		parts = append(parts, fmt.Sprintf("disk: asked for %s, the instance was created with %s", FormatSize(want.DiskBytes), FormatSize(have.DiskBytes)))
	}
	return strings.Join(parts, "; ")
}

// ParseSize parses a size a flag carries - "8GiB", "512MiB", "2GB" or a plain
// byte count - into bytes. KiB/MiB/GiB/TiB are powers of 1024 and
// KB/MB/GB/TB powers of 1000, which is what Lima's own unit parser takes them
// to mean, so a value parsed here is the value Lima would create. Anything else
// is refused rather than guessed at: "8G" and "1.5GiB" are not sizes this
// boundary accepts.
func ParseSize(s string) (int64, error) {
	trimmed := strings.TrimSpace(s)
	lower := strings.ToLower(trimmed)
	units := []struct {
		suffix string
		mult   int64
	}{
		{"kib", 1024}, {"mib", 1024 * 1024}, {"gib", 1024 * 1024 * 1024}, {"tib", 1024 * 1024 * 1024 * 1024},
		{"kb", 1000}, {"mb", 1000 * 1000}, {"gb", 1000 * 1000 * 1000}, {"tb", 1000 * 1000 * 1000 * 1000},
		{"b", 1},
	}
	mult := int64(1)
	number := lower
	for _, u := range units {
		if strings.HasSuffix(lower, u.suffix) {
			mult = u.mult
			number = strings.TrimSuffix(lower, u.suffix)
			break
		}
	}
	if number == "" {
		return 0, fmt.Errorf("%q is not a size; use a byte count or a value like 8GiB, 512MiB or 2GB", s)
	}
	for _, r := range number {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("%q is not a size; use a byte count or a value like 8GiB, 512MiB or 2GB", s)
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is not a size: %v", s, err)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%q is not a size; a guest size must be positive", s)
	}
	if n > math.MaxInt64/mult {
		return 0, fmt.Errorf("%q is too large a size", s)
	}
	return n * mult, nil
}

// FormatSize renders a byte count the way Lima's definition spells it: the
// largest binary unit that divides it exactly, else the plain byte count.
// Parsing the result gives the same count back.
func FormatSize(bytes int64) string {
	if bytes <= 0 {
		return "0B"
	}
	for _, u := range []struct {
		suffix string
		mult   int64
	}{{"GiB", 1024 * 1024 * 1024}, {"MiB", 1024 * 1024}, {"KiB", 1024}} {
		if bytes%u.mult == 0 {
			return fmt.Sprintf("%d%s", bytes/u.mult, u.suffix)
		}
	}
	return fmt.Sprintf("%dB", bytes)
}
