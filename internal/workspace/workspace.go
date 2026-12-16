// Package workspace is the security boundary for what host directories a
// guest may see: the allowlist of roots a workspace must live under, and the
// denylist backstop for a root configured too widely.
//
// It lives outside package main so the policy can be imported and tested in
// isolation, with explicit roots and forbidden paths, rather than only
// through the CLI. The CLI resolves symlinks before calling Check, and
// CheckWith is the pure core the environment-backed Check delegates to.
package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Forbidden is a host path a workspace must never be, contain, or (for a
// credential or state subtree) sit inside.
type Forbidden struct {
	Path string
	Why  string
	// Subtree refuses a workspace that is merely inside this path. It is false for
	// "/" and for the home directory: every path is inside /, and a directory inside
	// home is the ordinary case this whole flag exists to allow. It is true for the
	// credential stores, where a subdirectory is the same leak by a shorter path.
	Subtree bool
}

// ForbiddenWorkspaces lists what a workspace must not touch. Each entry is either a
// credential store the guest has no business reading, or state whose corruption
// hands the guest the host.
func ForbiddenWorkspaces() []Forbidden {
	var forbidden []Forbidden
	add := func(path, why string, subtree bool) {
		if path == "" {
			return
		}
		forbidden = append(forbidden, Forbidden{Path: path, Why: why, Subtree: subtree})
	}
	add("/", "the filesystem root", false)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return forbidden
	}
	add(home, "the home directory", false)
	add(filepath.Join(home, ".ssh"), "the SSH keys and config", true)
	add(filepath.Join(home, ".aws"), "the AWS credentials", true)
	// Lima keeps each instance's disk and definition under its store. A writable
	// mount of it would let the guest rewrite the disk it is running from.
	store := os.Getenv("LIMA_HOME")
	if store == "" {
		store = filepath.Join(home, ".lima")
	}
	add(store, "Lima's instance store", true)
	return forbidden
}

// RootsEnv names the environment variable holding the workspace allowlist.
//
// It is an environment variable rather than a flag because the allowlist is a
// property of the machine, not of one command: run, up, check and the rest all
// reach Check, and a flag would have to be repeated at every call site and
// could be dropped by one of them.
const RootsEnv = "CREW_WORKSPACE_ROOTS"

// defaultRoots is the allowlist when RootsEnv is not set at all.
//
// It names the directories the operator keeps code in rather than the home
// directory itself: a denylist cannot enumerate what else is in a home
// (~/.config with its gh credentials, ~/Library, ~/.gnupg, ~/.kube), so the
// default has to be the code roots. ~/projects is where this repository's own
// handoff document puts the operator's checkouts, ~/firstmate/projects is where
// the primary copies live on this host, and ~/.treehouse is the pool an agent lane
// works in, so a run against a lane worktree keeps working.
func defaultRoots() []string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return nil
	}
	return []string{
		filepath.Join(home, "projects"),
		filepath.Join(home, "firstmate", "projects"),
		filepath.Join(home, ".treehouse"),
	}
}

// Roots returns the resolved directories a workspace may live under.
//
// The variable has three states and they mean different things: unset takes the
// defaults, set to the empty string refuses every workspace, and set to a list
// allows exactly that list. Collapsing the first two into one would leave no way to
// say "none" without also changing every default-based call.
func Roots() []string {
	entries, configured := os.LookupEnv(RootsEnv)
	var candidates []string
	if configured {
		candidates = strings.Split(entries, string(os.PathListSeparator))
	} else {
		candidates = defaultRoots()
	}

	roots := make([]string, 0, len(candidates))
	for _, entry := range candidates {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		abs, err := filepath.Abs(entry)
		if err != nil {
			continue
		}
		// Roots are resolved for the same reason the workspace is: /tmp is a symlink
		// to /private/tmp on macOS, so an unresolved root would never match the
		// workspace it is supposed to allow. A root that does not resolve is kept as
		// written; it can then only match a workspace by coincidence, which fails
		// closed, and the refusal prints it so a typo in the configuration is visible.
		if real, err := filepath.EvalSymlinks(abs); err == nil {
			abs = real
		}
		roots = append(roots, abs)
	}
	return roots
}

// Check refuses a workspace that is outside every allowed root, or that is,
// contains, or is inside a forbidden path, using the configured roots and
// forbidden paths. The caller has already resolved symlinks.
func Check(resolved string) error {
	return CheckWith(resolved, Roots(), ForbiddenWorkspaces())
}

// CheckWith is Check against explicit roots and forbidden paths, so tests and
// callers that already hold a policy need not go through the environment.
//
// The allowlist comes first and the denylist second, and both run: the allowlist is
// what a directory has to earn, and the denylist is the backstop for a root that was
// configured too widely (RootsEnv=/ allows every workspace the denylist
// does not name). A refusal names the roots it was measured against, so a workspace
// outside them is a visible configuration question rather than a silent denial.
func CheckWith(resolved string, roots []string, forbidden []Forbidden) error {
	allowed := false
	for _, root := range roots {
		if Within(resolved, root) {
			allowed = true
			break
		}
	}
	switch {
	case !allowed && len(roots) == 0:
		return fmt.Errorf("workspace %s is outside the allowed workspace roots, of which none are configured; set %s to the directories a guest may see", resolved, RootsEnv)
	case !allowed:
		return fmt.Errorf("workspace %s is outside the allowed workspace roots: %s; set %s to change them", resolved, strings.Join(roots, ", "), RootsEnv)
	}
	return checkAgainstDenylist(resolved, forbidden)
}

// checkAgainstDenylist refuses a workspace that is, contains, or is inside
// a forbidden path. The caller has already resolved symlinks and established that
// the workspace is inside an allowed root.
//
// The directions matter differently. A workspace that *contains* ~/.ssh lets the
// guest read the operator's keys; one that *is inside* ~/.ssh is the same leak by a
// shorter path; and one that contains Lima's store lets the guest rewrite the disk it
// runs from. Being inside the home directory is deliberately fine, because that is
// where a project normally lives.
func checkAgainstDenylist(resolved string, forbidden []Forbidden) error {
	for _, entry := range forbidden {
		target := entry.Path
		if real, err := filepath.EvalSymlinks(target); err == nil {
			target = real
		}
		switch {
		case resolved == target:
			return fmt.Errorf("workspace %s is %s; expose a directory that does not include it", resolved, entry.Why)
		case entry.Subtree && Within(resolved, target):
			return fmt.Errorf("workspace %s is inside %s (%s); expose a directory outside it", resolved, target, entry.Why)
		case Within(target, resolved):
			return fmt.Errorf("workspace %s contains %s (%s); expose a directory that does not include it", resolved, target, entry.Why)
		}
	}
	return nil
}

// Within reports whether child is parent or below it, comparing whole path
// components so /a/bc is not treated as being inside /a/b.
func Within(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
