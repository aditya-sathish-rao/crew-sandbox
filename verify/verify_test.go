package verify

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// TestScriptsParse covers the failure that would otherwise surface at the worst
// moment: the scripts ship as data, so a syntax error in one is not noticed until
// an operator runs that phase against a live guest.
func TestScriptsParse(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not on PATH")
	}
	dir := t.TempDir()
	err := fs.WalkDir(scripts, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || filepath.Ext(name) != ".sh" {
			return err
		}
		data, err := scripts.ReadFile(name)
		if err != nil {
			return err
		}
		path := filepath.Join(dir, filepath.Base(name))
		if err := os.WriteFile(path, data, 0o600); err != nil {
			return err
		}
		if out, err := exec.Command("bash", "-n", path).CombinedOutput(); err != nil {
			t.Errorf("%s does not parse: %v\n%s", name, err, out)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the embedded scripts: %v", err)
	}
}

// TestStageShipsEveryRunner guards the embedding pattern: a file missing from it
// builds and runs, and only fails when a phase tries to stage a script that is not
// in the binary.
func TestStageShipsEveryRunner(t *testing.T) {
	dir := t.TempDir()
	driver, err := Stage(dir)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	for _, path := range []string{
		driver,
		filepath.Join(dir, "gates", "headless.sh"),
		filepath.Join(dir, "redteam", "redteam.sh"),
		filepath.Join(dir, "gates", "broker-ruleset.json"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("not staged: %v", err)
		}
	}
}

// TestSshdAuthReadsWhatSshdReads executes the reader behind the headless gate's
// keys-only verdict. The expectations come from sshd_config(5) and from the
// daemon's own `sshd -T`: keywords are case-insensitive, `Include` and `Include=`
// pull a file in at that line, the first value wins across the deprecated
// `ChallengeResponseAuthentication` spelling, and a `Match` block (including
// `Match all`) overrides the global section for the connections it covers.
func TestSshdAuthReadsWhatSshdReads(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not on PATH")
	}
	dir := t.TempDir()
	driver, err := Stage(dir)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	helper := filepath.Join(filepath.Dir(driver), "sshd-auth.sh")

	cases := []struct {
		name    string
		config  string
		files   map[string]string
		want    []string
		wantErr bool
	}{
		{
			name:   "both keywords off",
			config: "PasswordAuthentication no\nKbdInteractiveAuthentication no\n",
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no"},
		},
		{
			name:   "the deprecated spelling is the same option",
			config: "ChallengeResponseAuthentication no\n",
			want:   []string{"global kbdinteractiveauthentication no"},
		},
		{
			name:   "the first spelling obtained wins",
			config: "ChallengeResponseAuthentication yes\nKbdInteractiveAuthentication no\n",
			want:   []string{"global kbdinteractiveauthentication yes"},
		},
		{
			name:   "values are case-insensitive",
			config: "PasswordAuthentication No\nKbdInteractiveAuthentication No\n",
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no"},
		},
		{
			name:   "a lowercase include is expanded in place",
			config: "include {{dir}}/010-auth.conf\nPasswordAuthentication no\n",
			files:  map[string]string{"010-auth.conf": "PasswordAuthentication yes\n"},
			want:   []string{"global passwordauthentication yes"},
		},
		{
			name:   "an Include= line is expanded in place",
			config: "Include={{dir}}/010-auth.conf\nPasswordAuthentication no\n",
			files:  map[string]string{"010-auth.conf": "PasswordAuthentication yes\n"},
			want:   []string{"global passwordauthentication yes"},
		},
		{
			name:   "Match all overrides the global section",
			config: "PasswordAuthentication no\nKbdInteractiveAuthentication no\nMatch all\nPasswordAuthentication yes\n",
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no", "match passwordauthentication yes"},
		},
		{
			name:   "a conditional Match block overrides the global section",
			config: "PasswordAuthentication no\nKbdInteractiveAuthentication no\nMatch User backup\nPasswordAuthentication yes\n",
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no", "match passwordauthentication yes"},
		},
		{
			name:   "the deprecated spelling inside a Match block still overrides",
			config: "PasswordAuthentication no\nKbdInteractiveAuthentication no\nMatch User backup\nChallengeResponseAuthentication yes\n",
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no", "match kbdinteractiveauthentication yes"},
		},
		{
			name:   "a Match block that only turns things off is not an override",
			config: "PasswordAuthentication yes\nMatch User backup\nPasswordAuthentication no\n",
			want:   []string{"global passwordauthentication yes"},
		},
		{
			name:   "an Include inside a Match block is part of it",
			config: "PasswordAuthentication no\nKbdInteractiveAuthentication no\nMatch User backup\nInclude {{dir}}/010-auth.conf\n",
			files:  map[string]string{"010-auth.conf": "KbdInteractiveAuthentication yes\n"},
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no", "match kbdinteractiveauthentication yes"},
		},
		{
			name:   "a Match block ends with the file that contains it",
			config: "PasswordAuthentication no\nInclude {{dir}}/010-auth.conf\nKbdInteractiveAuthentication no\n",
			files:  map[string]string{"010-auth.conf": "Match User backup\nPasswordAuthentication no\n"},
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no"},
		},
		{
			name:   "a Match block in an Include can still turn a password on",
			config: "PasswordAuthentication no\nKbdInteractiveAuthentication no\nInclude {{dir}}/010-auth.conf\n",
			files:  map[string]string{"010-auth.conf": "Match User backup\nPasswordAuthentication yes\n"},
			want:   []string{"global kbdinteractiveauthentication no", "global passwordauthentication no", "match passwordauthentication yes"},
		},
		{
			name:    "a self-including file terminates and fails",
			config:  "Include {{dir}}/sshd_config\n",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sub := t.TempDir()
			config := filepath.Join(sub, "sshd_config")
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatalf("writing %s: %v", path, err)
				}
			}
			write(config, strings.ReplaceAll(tc.config, "{{dir}}", sub))
			for name, content := range tc.files {
				write(filepath.Join(sub, name), content)
			}

			out, err := exec.Command("bash", helper, config).Output()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected a failure, got output:\n%s", out)
				}
				return
			}
			if err != nil {
				t.Fatalf("sshd-auth.sh: %v", err)
			}
			var lines []string
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if line != "" {
					lines = append(lines, line)
				}
			}
			sort.Strings(lines)
			want := append([]string(nil), tc.want...)
			sort.Strings(want)
			if !reflect.DeepEqual(lines, want) {
				t.Errorf("sshd-auth.sh read\n%s\nwant\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"))
			}
		})
	}

	t.Run("an unreadable include fails instead of being skipped", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root can read a mode 000 file")
		}
		sub := t.TempDir()
		config := filepath.Join(sub, "sshd_config")
		include := filepath.Join(sub, "010-auth.conf")
		if err := os.WriteFile(include, []byte("PasswordAuthentication yes\n"), 0o000); err != nil {
			t.Fatalf("writing %s: %v", include, err)
		}
		if err := os.WriteFile(config, []byte("Include "+include+"\nPasswordAuthentication no\n"), 0o600); err != nil {
			t.Fatalf("writing %s: %v", config, err)
		}
		if out, err := exec.Command("bash", helper, config).Output(); err == nil {
			t.Fatalf("an unreadable include was skipped, got:\n%s", out)
		}
	})

	// sshd accepts sixteen nested Includes and refuses the seventeenth, so the
	// reader must stop at the same place instead of recursing to a resource limit.
	for _, tc := range []struct {
		depth   int
		wantErr bool
	}{{16, false}, {17, true}} {
		t.Run(fmt.Sprintf("Include nesting of %d", tc.depth), func(t *testing.T) {
			sub := t.TempDir()
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatalf("writing %s: %v", path, err)
				}
			}
			for i := 1; i <= tc.depth; i++ {
				write(filepath.Join(sub, fmt.Sprintf("f%d.conf", i)), fmt.Sprintf("Include %s/f%d.conf\n", sub, i+1))
			}
			write(filepath.Join(sub, fmt.Sprintf("f%d.conf", tc.depth+1)), "PasswordAuthentication no\n")

			_, err := exec.Command("bash", helper, filepath.Join(sub, "f1.conf")).Output()
			if tc.wantErr && err == nil {
				t.Fatalf("expected sshd's include limit to be enforced")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("sshd-auth.sh rejected a depth sshd accepts: %v", err)
			}
		})
	}
}
