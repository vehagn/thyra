package git

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/gittest"
)

// GitHub's and GitLab's hints to open a pull (merge) request go; anything else the
// remote says stays.
func TestPushFilter(t *testing.T) {
	t.Parallel()

	in := "remote: \n" +
		"remote: Create a pull request for 'feature/new-homelab' on GitHub by visiting:\n" +
		"remote:      https://github.com/vehagn/homelab/pull/new/feature/new-homelab\n" +
		"remote: \n" +
		"remote: To create a merge request for x, visit:\n" +
		"remote:   https://gitlab.com/a/b/-/merge_requests/new?merge_request%5Bsource_branch%5D=x\n" +
		"remote: warning: File big.iso is 52.00 MB\n" +
		"error: failed to push some refs"

	var out bytes.Buffer

	f := &pushFilter{w: &out}
	// In pieces, as a pipe hands them over.
	for _, piece := range []string{in[:7], in[7:90], in[90:]} {
		f.Write([]byte(piece))
	}

	f.flush()

	want := "remote: warning: File big.iso is 52.00 MB\nerror: failed to push some refs"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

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
	t.Parallel()

	for name, c := range map[string]struct {
		make func(t *testing.T, r *gittest.Repo, g Repo)
		want string
	}{
		"ignored": {func(t *testing.T, r *gittest.Repo, _ Repo) {
			r.Commit("ignore", map[string]string{".gitignore": "/.thyra/\n"})
		}, ""},
		"not ignored": {func(*testing.T, *gittest.Repo, Repo) {}, "git doesn't ignore .thyra/"},
		"a link to a folder in git": {func(t *testing.T, r *gittest.Repo, _ Repo) {
			r.Commit("ignore", map[string]string{".gitignore": ".thyra\n", "shared/readme": "for all\n"})
			link(t, r.Dir, ".thyra", "shared")
		}, "has to be a folder"},
		"a link inside it that git has": {func(t *testing.T, r *gittest.Repo, g Repo) {
			r.Commit("ignore", map[string]string{".gitignore": "/.thyra/\n", "shared/readme": "for all\n"})
			link(t, r.Dir, ".thyra/ca", "../shared")

			if _, err := g.Run("add", "-f", ".thyra/ca"); err != nil {
				t.Fatal(err)
			}
		}, "git has files in .thyra/, e.g. .thyra/ca"},
	} {
		t.Run(name, func(t *testing.T) {

			r := gittest.New(t, "sha256")
			g := Repo{Dir: r.Dir}
			c.make(t, r, g)

			err := g.IgnoresKeys()
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("err %v, want %q", err, c.want)
			}
		})
	}
}

// A file that git can't tell about counts as one it could commit, and one outside a checkout
// doesn't.
func TestTracks(t *testing.T) {
	t.Parallel()

	r := gittest.New(t, "sha256")
	r.Commit("ignore", map[string]string{".gitignore": "/secret/\n", "shared/readme": "for all\n"})
	link(t, r.Dir, "link", "shared")

	for file, want := range map[string]bool{"secret/key": false, "shared/key": true, "link/key": true} {
		if got := (Repo{Dir: r.Dir}).Tracks(filepath.Join(r.Dir, file)); got != want {
			t.Errorf("%s: %t, want %t", file, got, want)
		}
	}

	if dir := t.TempDir(); (Repo{Dir: dir}).Tracks(filepath.Join(dir, "key")) {
		t.Error("git tracks a file outside a checkout")
	}
}
