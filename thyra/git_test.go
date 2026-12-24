package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/workspace"
)

// link makes a link at name, relative to dir, that leads to target.
func link(t *testing.T, dir, name, target string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// The keys only go where no commit takes them along.
func TestIgnoresKeys(t *testing.T) {
	for name, c := range map[string]struct {
		make func(t *testing.T, r *gittest.Repo, g gitRepo)
		want string
	}{
		"ignored": {func(t *testing.T, r *gittest.Repo, _ gitRepo) {
			r.Commit("ignore", map[string]string{".gitignore": "/.thyra/\n"})
		}, ""},
		"not ignored": {func(*testing.T, *gittest.Repo, gitRepo) {}, "git doesn't ignore .thyra/"},
		"a link to a folder in git": {func(t *testing.T, r *gittest.Repo, _ gitRepo) {
			r.Commit("ignore", map[string]string{".gitignore": ".thyra\n", "shared/readme": "for all\n"})
			link(t, r.Dir, ".thyra", "shared")
		}, "has to be a folder"},
		"a link inside it that git has": {func(t *testing.T, r *gittest.Repo, g gitRepo) {
			r.Commit("ignore", map[string]string{".gitignore": "/.thyra/\n", "shared/readme": "for all\n"})
			link(t, r.Dir, ".thyra/ca", "../shared")

			if _, err := g.run("add", "-f", ".thyra/ca"); err != nil {
				t.Fatal(err)
			}
		}, "git has files in .thyra/, e.g. .thyra/ca"},
	} {
		t.Run(name, func(t *testing.T) {
			isolateGit(t)

			r := gittest.New(t, "sha256")
			g := gitRepo{dir: r.Dir}
			c.make(t, r, g)

			err := g.ignoresKeys()
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
}

// A file that git can't tell about counts as one it could commit, and one outside a checkout
// doesn't.
func TestTracks(t *testing.T) {
	isolateGit(t)

	r := gittest.New(t, "sha256")
	r.Commit("ignore", map[string]string{".gitignore": "/secret/\n", "shared/readme": "for all\n"})
	link(t, r.Dir, "link", "shared")

	for file, want := range map[string]bool{"secret/key": false, "shared/key": true, "link/key": true} {
		if got := (gitRepo{dir: r.Dir}).tracks(filepath.Join(r.Dir, file)); got != want {
			t.Errorf("%s: %t, want %t", file, got, want)
		}
	}

	if dir := t.TempDir(); (gitRepo{dir: dir}).tracks(filepath.Join(dir, "key")) {
		t.Error("git tracks a file outside a checkout")
	}
}

// Neither thyra init nor thyra restore writes keys through a link that a clone came with.
func TestKeysNotThroughLink(t *testing.T) {
	isolateGit(t)
	captureUI(t)
	t.Setenv("HOME", t.TempDir())

	r := gittest.New(t, "sha256")
	r.Commit("a trap", map[string]string{".gitignore": ".thyra\n", "shared/readme": "for all\n"})
	link(t, r.Dir, workspace.DirName, "shared")

	if err := dispatch([]string{"init", r.Dir, "--yes", "--thyra-url", "https://192.0.2.5:8443"}); err == nil || !strings.Contains(err.Error(), "has to be a folder") {
		t.Errorf("init: %v", err)
	}

	t.Chdir(r.Dir)

	backup := filepath.Join(t.TempDir(), "backup.age")
	if err := os.WriteFile(backup, []byte("age"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := dispatch([]string{"restore", backup}); err == nil || !strings.Contains(err.Error(), "has to be a folder") {
		t.Errorf("restore: %v", err)
	}

	if files := filesIn(t, filepath.Join(r.Dir, "shared")); len(files) != 1 {
		t.Errorf("shared/ has %v", sortedKeys(files))
	}
}
