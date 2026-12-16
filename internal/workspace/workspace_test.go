package workspace

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// realPath resolves a directory the way the workspace check does, so an assertion
// on a refusal message compares against the path the check actually reports.
func realPath(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

func mkdirAll(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// unsetRootsEnv removes the allowlist variable, so the test sees the defaults
// the way an operator who configured nothing does.
func unsetRootsEnv(t *testing.T) {
	t.Helper()
	old, wasSet := os.LookupEnv(RootsEnv)
	if err := os.Unsetenv(RootsEnv); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if wasSet {
			_ = os.Setenv(RootsEnv, old)
			return
		}
		_ = os.Unsetenv(RootsEnv)
	})
}

func TestWithin(t *testing.T) {
	cases := []struct {
		name          string
		child, parent string
		want          bool
	}{
		{"itself", "/a/b", "/a/b", true},
		{"below", "/a/b/c", "/a/b", true},
		{"the root contains everything", "/a/b", "/", true},
		{"a sibling sharing a prefix is not inside", "/a/bc", "/a/b", false},
		{"the parent is not inside the child", "/a", "/a/b", false},
		{"an unrelated path", "/x/y", "/a/b", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Within(c.child, c.parent); got != c.want {
				t.Fatalf("Within(%q, %q) = %v, want %v", c.child, c.parent, got, c.want)
			}
		})
	}
}

// TestCheckWithDenylistBackstop covers the denylist directions against a root
// configured too widely: with "/" as the only root the allowlist allows
// everything, so each refusal below is the denylist working on its own.
func TestCheckWithDenylistBackstop(t *testing.T) {
	home := realPath(t, t.TempDir())
	ssh := filepath.Join(home, ".ssh")
	aws := filepath.Join(home, ".aws")
	store := filepath.Join(home, "lima-store")
	projects := filepath.Join(home, "projects")
	mkdirAll(t, ssh, aws, store, filepath.Join(ssh, "keys"), filepath.Join(aws, "sub"), filepath.Join(store, "instance"), projects)

	forbidden := []Forbidden{
		{Path: "/", Why: "the filesystem root"},
		{Path: home, Why: "the home directory"},
		{Path: ssh, Why: "the SSH keys and config", Subtree: true},
		{Path: aws, Why: "the AWS credentials", Subtree: true},
		{Path: store, Why: "Lima's instance store", Subtree: true},
	}
	tooWide := []string{"/"}

	cases := []struct {
		name      string
		workspace string
		roots     []string
		want      string // substring of the refusal; empty means accepted
	}{
		{"the filesystem root", "/", tooWide, "is the filesystem root"},
		{"the home directory", home, tooWide, "is the home directory"},
		{"the SSH directory", ssh, tooWide, "is the SSH keys and config"},
		{"a directory inside the SSH directory", filepath.Join(ssh, "keys"), tooWide, "is inside"},
		{"the AWS directory", aws, tooWide, "is the AWS credentials"},
		{"a directory inside the AWS directory", filepath.Join(aws, "sub"), tooWide, "is inside"},
		{"Lima's instance store", store, tooWide, "is Lima's instance store"},
		{"a directory inside Lima's store", filepath.Join(store, "instance"), tooWide, "is inside"},
		{"a directory above home, which contains it", filepath.Dir(home), tooWide, "contains"},
		{"an ordinary project inside home under a wide root", projects, tooWide, ""},
		{"an ordinary project inside its allowed root", projects, []string{projects}, ""},
		{"a project inside home is allowed when home is the root", projects, []string{home}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckWith(c.workspace, c.roots, forbidden)
			if c.want == "" {
				if err != nil {
					t.Fatalf("workspace %s was refused: %v", c.workspace, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("workspace %s was accepted, want a refusal containing %q", c.workspace, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refusal for %s = %q, want it to contain %q", c.workspace, err, c.want)
			}
			if strings.Contains(err.Error(), "allowed workspace roots") {
				t.Fatalf("the allowlist refused %s, so the denylist went untested: %v", c.workspace, err)
			}
		})
	}
}

func TestCheckWithAllowlist(t *testing.T) {
	home := realPath(t, t.TempDir())
	projects := filepath.Join(home, "projects")
	toolConfig := filepath.Join(home, ".config")
	sibling := filepath.Join(home, "projects2")
	mkdirAll(t, projects, filepath.Join(toolConfig, "gh"), sibling)
	forbidden := []Forbidden{
		{Path: "/", Why: "the filesystem root"},
		{Path: home, Why: "the home directory"},
		{Path: filepath.Join(home, ".ssh"), Why: "the SSH keys and config", Subtree: true},
	}

	cases := []struct {
		name      string
		workspace string
		roots     []string
		want      string
	}{
		{"outside every root names the roots", toolConfig, []string{projects}, "outside the allowed workspace roots: " + projects},
		{"no roots configured", projects, nil, "none are configured"},
		{"a sibling sharing the root's prefix is outside it", sibling, []string{projects}, "outside the allowed workspace roots"},
		{"the root itself is inside it", projects, []string{projects}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := CheckWith(c.workspace, c.roots, forbidden)
			if c.want == "" {
				if err != nil {
					t.Fatalf("workspace %s was refused: %v", c.workspace, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("workspace %s was accepted, want a refusal containing %q", c.workspace, c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("refusal for %s = %q, want it to contain %q", c.workspace, err, c.want)
			}
		})
	}
}

func TestRoots(t *testing.T) {
	t.Run("unset takes the defaults", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		unsetRootsEnv(t)
		for _, dir := range []string{
			filepath.Join(home, "projects"),
			filepath.Join(home, "firstmate", "projects"),
			filepath.Join(home, ".treehouse"),
		} {
			mkdirAll(t, dir)
		}
		want := []string{
			realPath(t, filepath.Join(home, "projects")),
			realPath(t, filepath.Join(home, "firstmate", "projects")),
			realPath(t, filepath.Join(home, ".treehouse")),
		}
		got := Roots()
		if len(got) != len(want) {
			t.Fatalf("Roots() = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Roots()[%d] = %q, want %q (all: %v)", i, got[i], want[i], got)
			}
		}
	})

	t.Run("set empty allows none", func(t *testing.T) {
		t.Setenv(RootsEnv, "")
		if got := Roots(); len(got) != 0 {
			t.Fatalf("Roots() = %v, want none", got)
		}
	})

	t.Run("set resolves symlinked roots", func(t *testing.T) {
		// On macOS the temp directory a test gets, /tmp and /var are all behind
		// symlinks, so an allowlist compared as written would allow nothing at all.
		home := t.TempDir()
		realRoot := filepath.Join(t.TempDir(), "projects")
		mkdirAll(t, realRoot)
		rootLink := filepath.Join(home, "projects")
		if err := os.Symlink(realRoot, rootLink); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
		t.Setenv(RootsEnv, rootLink)
		got := Roots()
		if len(got) != 1 || got[0] != realPath(t, realRoot) {
			t.Fatalf("Roots() = %v, want [%q]", got, realPath(t, realRoot))
		}
		// And a workspace under the real root passes the check the CLI runs.
		project := filepath.Join(realRoot, "work")
		mkdirAll(t, project)
		t.Setenv("HOME", home)
		if err := Check(realPath(t, project)); err != nil {
			t.Fatalf("Check refused a workspace under a symlinked root: %v", err)
		}
	})
}

func TestWorkspaceRefusesASymlinkToHome(t *testing.T) {
	// The textual path is innocent; the resolved one is not. This is why the check
	// runs after EvalSymlinks. The home directory is itself an allowed root here, so
	// the refusal can only come from the denylist.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(RootsEnv, home)
	link := filepath.Join(t.TempDir(), "innocent")
	if err := os.Symlink(home, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := Check(realPath(t, link)); err == nil {
		t.Fatal("a symlink that resolves to the home directory was accepted")
	}
}

func TestWorkspaceAllowlistRefusesTheOperatorsToolConfig(t *testing.T) {
	// The leak this replaces: a denylist named ~/.ssh, ~/.aws and the Lima store, so
	// ~/.config, ~/.kube and ~/Library were all accepted, and ~/.config holds gh's
	// credentials, the git config and every tool's settings. ~/.config stands for
	// the shape here because a home has more such directories than a denylist can
	// enumerate.
	home := t.TempDir()
	t.Setenv("HOME", home)
	projects := filepath.Join(home, "projects")
	toolConfig := filepath.Join(home, ".config")
	mkdirAll(t, projects, filepath.Join(toolConfig, "gh"))
	t.Setenv(RootsEnv, projects)

	err := Check(realPath(t, toolConfig))
	if err == nil {
		t.Fatal("a workspace at ~/.config was accepted")
	}
	// The refusal has to name what it was measured against, or an operator whose
	// project lives elsewhere cannot tell which root to widen.
	if !strings.Contains(err.Error(), realPath(t, projects)) {
		t.Fatalf("refusal did not name the allowed root: %v", err)
	}
}

func TestWorkspaceAllowlistConfiguredEmptyRefusesEverything(t *testing.T) {
	// An empty configuration is the deliberate "allow nothing" setting, not the
	// defaults: a machine that sets the variable to empty means it.
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := filepath.Join(home, "projects", "work")
	mkdirAll(t, project)
	t.Setenv(RootsEnv, "")

	err := Check(realPath(t, project))
	if err == nil {
		t.Fatal("an empty allowlist accepted a workspace")
	}
	if !strings.Contains(err.Error(), "none are configured") {
		t.Fatalf("unhelpful refusal for an empty allowlist: %v", err)
	}
}

func TestWorkspaceDefaultsAllowTheOperatorsProjectDirectory(t *testing.T) {
	// A default that refuses the operator's own project directory would be a
	// security fix nobody can use, so the default roots are exercised the way a real
	// run reaches them rather than assumed from the list.
	home := t.TempDir()
	t.Setenv("HOME", home)
	unsetRootsEnv(t)
	project := filepath.Join(home, "projects", "crew-sandbox")
	mkdirAll(t, project)

	if err := Check(realPath(t, project)); err != nil {
		t.Fatalf("Check refused the default project path: %v", err)
	}
}

func TestWorkspaceAllowlistRefusesASymlinkThatEscapesTheRoots(t *testing.T) {
	// The comparison is made after resolution, so a link that sits inside an allowed
	// root cannot carry the mount outside it.
	home := t.TempDir()
	t.Setenv("HOME", home)
	projects := filepath.Join(home, "projects")
	outside := filepath.Join(home, ".config")
	mkdirAll(t, projects, outside)
	link := filepath.Join(projects, "innocent")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	t.Setenv(RootsEnv, projects)

	err := Check(realPath(t, link))
	if err == nil {
		t.Fatal("a symlink that resolves outside the allowed roots was accepted")
	}
	if !strings.Contains(err.Error(), realPath(t, outside)) {
		t.Fatalf("refusal did not name the resolved workspace: %v", err)
	}
}
