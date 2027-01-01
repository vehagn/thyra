// Package git runs git in the cluster's repository, and checks that no commit takes the keys along.
package git

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/workspace"
)

// Repo runs the git command line in a checkout, so that commits are made the way
// the user's own git makes them, signed too if it signs (commit.gpgsign).
type Repo struct{ Dir string }

// Run runs git, and returns what it says without the space around it.
func (g Repo) Run(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", g.Dir}, args...)...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}

		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}

	return strings.TrimSpace(stdout.String()), nil
}

// Interactive runs git with the terminal attached, for what may ask for a passphrase or
// a touch (signing, pushing).
func (g Repo) Interactive(args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", g.Dir}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}

	return nil
}

// IsCheckout reports whether dir is the top of a git checkout.
func (g Repo) IsCheckout() bool {
	top, err := g.Run("rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}

	a, _ := filepath.EvalSymlinks(top)
	b, _ := filepath.EvalSymlinks(g.Dir)

	return a == b
}

// Branch is the checked-out branch, also on a repository without commits.
func (g Repo) Branch() string {
	b, _ := g.Run("symbolic-ref", "--short", "HEAD")

	return b
}

// HasCommits reports whether anything is committed on this branch.
func (g Repo) HasCommits() bool {
	_, err := g.Run("rev-parse", "--verify", "-q", "HEAD")

	return err == nil
}

// BranchExists reports whether there's a branch with this name here.
func (g Repo) BranchExists(name string) bool {
	_, err := g.Run("rev-parse", "--verify", "-q", "refs/heads/"+name)

	return err == nil
}

// Tracks reports whether git could commit a file: it's in a checkout, and git doesn't say that
// it's ignored. Git can't tell for one behind a link, and that counts as well.
func (g Repo) Tracks(file string) bool {
	if in, err := g.Run("rev-parse", "--is-inside-work-tree"); err != nil || in != "true" {
		return false
	}

	_, err := g.Run("check-ignore", "-q", "--", file)

	return err != nil
}

// KeepsOut checks that git has nothing in .thyra/, and that it's a folder of its own: what we
// write there would otherwise end up in a commit, e.g. through a link to a folder that git has.
func (g Repo) KeepsOut() error {
	if err := workspace.CheckDir(g.Dir); err != nil {
		return err
	}

	files, err := g.Run("ls-files", "--", workspace.DirName)
	if err != nil {
		return err
	}

	if files == "" {
		return nil
	}

	first, _, _ := strings.Cut(files, "\n")

	return fmt.Errorf("git has files in %s/, e.g. %s, and that's where we keep the cluster's keys. "+
		"Take a look at them, remove them with git rm -r --cached %s, commit that, and try again", workspace.DirName, first, workspace.DirName)
}

// IgnoresKeys checks that a commit can't take the keys in .thyra/ along.
func (g Repo) IgnoresKeys() error {
	if err := g.KeepsOut(); err != nil {
		return err
	}

	if g.Tracks(filepath.Join(g.Dir, workspace.DirName, workspace.SecretsBundle)) {
		return fmt.Errorf("git doesn't ignore %s/ here, so the keys could end up in a commit. Add %s/ to .gitignore and try again", workspace.DirName, workspace.DirName)
	}

	return nil
}

// RemoteURL is where origin is, or empty without one.
func (g Repo) RemoteURL() string {
	u, _ := g.Run("remote", "get-url", "origin")

	return u
}

// Committed reports whether the last commit has a file.
func (g Repo) Committed(path string) bool {
	_, err := g.Run("cat-file", "-e", "HEAD:./"+path)

	return err == nil
}

// Has reports whether a file or folder is in the checkout, or was when git last looked.
func (g Repo) Has(path string) bool {
	known, _ := g.Run("ls-files", "--", path)

	_, err := os.Stat(filepath.Join(g.Dir, path))

	return known != "" || err == nil
}

// Uncommitted are the files in path that differ from the last commit, and new ones.
func (g Repo) Uncommitted(paths ...string) []string {
	out, err := g.Run(append([]string{"status", "--porcelain", "--no-renames", "--untracked-files=all", "-z", "--"}, paths...)...)
	if err != nil { // not a checkout: a remote repository
		return nil
	}

	var files []string

	// Run trims the first line, whose status may start with a space.
	for _, l := range strings.FieldsFunc(out, func(r rune) bool { return r == 0 }) {
		_, file, _ := strings.Cut(strings.TrimSpace(l), " ")
		files = append(files, strings.TrimSpace(file))
	}

	return files
}

// Stage stages paths, and returns the files in them that a commit would change.
func (g Repo) Stage(paths ...string) ([]string, error) {
	// git add refuses a path that is nowhere, such as one whose removal is staged already.
	there := slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return !g.Has(p) })

	if len(there) > 0 {
		if _, err := g.Run(append([]string{"add", "-A", "--"}, there...)...); err != nil {
			return nil, err
		}
	}

	out, err := g.Run(append([]string{"diff", "--cached", "--name-only", "--no-renames", "--relative", "-z", "--"}, paths...)...)

	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), err
}

// StagedSummary is what a commit of paths would hold: a file per line, with its lines
// added and removed and whether it is new or gone.
func (g Repo) StagedSummary(paths ...string) (string, error) {
	if !g.HasCommits() {
		return g.Run(append([]string{"diff", "--cached", "--compact-summary", "--root", "--no-color", "--"}, paths...)...)
	}

	return g.Run(append([]string{"diff", "--cached", "--compact-summary", "--find-renames", "--no-color", "--"}, paths...)...)
}

// ShowStaged shows the staged diff on the terminal, through git's pager.
func (g Repo) ShowStaged(paths ...string) error {
	cmd := exec.Command("git", append([]string{"-C", g.Dir, "diff", "--cached", "--find-renames", "--"}, paths...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	return cmd.Run()
}

// CommitMessage is a message for a commit in conventional commits style, with the cluster as
// its scope.
func CommitMessage(cluster, kind, what string) string {
	return fmt.Sprintf("%s(%s): %s", kind, cluster, what)
}

// CommitStaged commits files as they are staged, and leaves whatever else is staged where it
// is. Whether the commit is signed is up to git's own settings.
func (g Repo) CommitStaged(message string, files ...string) error {
	if err := g.Interactive(append([]string{"--literal-pathspecs", "commit", "-q", "-m", message, "--"}, files...)...); err != nil {
		return errors.New("git couldn't commit this, for the reason above")
	}

	return nil
}

// Pushed reports whether origin's branch has the commit checked out here.
func (g Repo) Pushed(branch string) bool {
	if _, err := g.Run("fetch", "-q", "origin", branch); err != nil {
		return false // not there, or origin out of reach: pushing tells
	}

	_, err := g.Run("merge-base", "--is-ancestor", "HEAD", "FETCH_HEAD")

	return err == nil
}

// Push pushes branch to origin, with the terminal attached for a passphrase or a touch.
// The forge's "create a pull request" hint is left out: Thyra follows the branch itself,
// so a branch of its own needs no pull request. Every other line of the remote is kept.
func (g Repo) Push(branch string) error {
	cmd := exec.Command("git", "-C", g.Dir, "push", "-q", "-u", "origin", branch)

	f := &pushFilter{w: os.Stderr}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, f

	err := cmd.Run()
	f.flush()

	if err != nil {
		return fmt.Errorf("git couldn't push %s to origin, for the reason above", branch)
	}

	return nil
}

// pushFilter drops the pull (or merge) request hints GitHub and GitLab send on a push of
// a new branch, and the blank remote lines around them.
type pushFilter struct {
	w   io.Writer
	buf []byte
}

func (f *pushFilter) Write(p []byte) (int, error) {
	f.buf = append(f.buf, p...)

	for {
		i := bytes.IndexByte(f.buf, '\n')
		if i < 0 {
			break
		}

		f.line(f.buf[:i+1])
		f.buf = f.buf[i+1:]
	}

	return len(p), nil
}

func (f *pushFilter) flush() {
	if len(f.buf) > 0 {
		f.line(f.buf)
		f.buf = nil
	}
}

func (f *pushFilter) line(l []byte) {
	if rest, ok := bytes.CutPrefix(l, []byte("remote:")); ok {
		text := strings.ToLower(strings.TrimSpace(string(rest)))

		switch {
		case text == "",
			strings.Contains(text, "pull request"), strings.Contains(text, "/pull/new/"),
			strings.Contains(text, "merge request"), strings.Contains(text, "/merge_requests/new"):
			return
		}
	}

	f.w.Write(l)
}
