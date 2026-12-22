package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// gitRepo runs the git command line in a checkout, so that commits are made the way
// the user's own git makes them, signed too if it signs (commit.gpgsign).
type gitRepo struct{ dir string }

func (g gitRepo) run(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", g.dir}, args...)...)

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

// interactive runs git with the terminal attached, for what may ask for a passphrase or
// a touch (signing, pushing).
func (g gitRepo) interactive(args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", g.dir}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}

	return nil
}

func (g gitRepo) config(key string) string {
	v, _ := g.run("config", "--get", key)

	return v
}

// isCheckout reports whether dir is the top of a git checkout.
func (g gitRepo) isCheckout() bool {
	top, err := g.run("rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}

	a, _ := filepath.EvalSymlinks(top)
	b, _ := filepath.EvalSymlinks(g.dir)

	return a == b
}

// branch is the checked-out branch, also on a repository without commits.
func (g gitRepo) branch() string {
	b, _ := g.run("symbolic-ref", "--short", "HEAD")

	return b
}

func (g gitRepo) hasCommits() bool {
	_, err := g.run("rev-parse", "--verify", "-q", "HEAD")

	return err == nil
}

func (g gitRepo) branchExists(name string) bool {
	_, err := g.run("rev-parse", "--verify", "-q", "refs/heads/"+name)

	return err == nil
}

// tracks reports whether git would commit a file: it is in the checkout, and nothing
// ignores it.
func (g gitRepo) tracks(file string) bool {
	err := exec.Command("git", "-C", g.dir, "check-ignore", "-q", "--", file).Run()
	exit, ok := errors.AsType[*exec.ExitError](err)

	return ok && exit.ExitCode() == 1 // 0: ignored; 128: no checkout
}

func (g gitRepo) remoteURL() string {
	u, _ := g.run("remote", "get-url", "origin")

	return u
}

// committed reports whether the last commit has a file.
func (g gitRepo) committed(path string) bool {
	_, err := g.run("cat-file", "-e", "HEAD:./"+path)

	return err == nil
}

// has reports whether a file or folder is in the checkout, or was when git last looked.
func (g gitRepo) has(path string) bool {
	known, _ := g.run("ls-files", "--", path)

	return known != "" || fileExists(filepath.Join(g.dir, path))
}

// uncommitted are the files in path that differ from the last commit, and new ones.
func (g gitRepo) uncommitted(path string) []string {
	out, err := g.run("status", "--porcelain", "--no-renames", "--untracked-files=all", "-z", "--", path)
	if err != nil { // not a checkout: a remote repository
		return nil
	}

	var files []string

	// run trims the first line, whose status may start with a space.
	for _, l := range strings.FieldsFunc(out, func(r rune) bool { return r == 0 }) {
		_, file, _ := strings.Cut(strings.TrimSpace(l), " ")
		files = append(files, strings.TrimSpace(file))
	}

	return files
}

// stage stages paths, and returns the files in them that a commit would change.
func (g gitRepo) stage(paths ...string) ([]string, error) {
	// git add refuses a path that is nowhere, such as one whose removal is staged already.
	there := slices.DeleteFunc(slices.Clone(paths), func(p string) bool { return !g.has(p) })

	if len(there) > 0 {
		if _, err := g.run(append([]string{"add", "-A", "--"}, there...)...); err != nil {
			return nil, err
		}
	}

	out, err := g.run(append([]string{"diff", "--cached", "--name-only", "--no-renames", "--relative", "-z", "--"}, paths...)...)

	return strings.FieldsFunc(out, func(r rune) bool { return r == 0 }), err
}

// stagedSummary is what a commit of paths would hold: a file per line, with its lines
// added and removed and whether it is new or gone.
func (g gitRepo) stagedSummary(paths ...string) (string, error) {
	if !g.hasCommits() {
		return g.run(append([]string{"diff", "--cached", "--compact-summary", "--root", "--no-color", "--"}, paths...)...)
	}

	return g.run(append([]string{"diff", "--cached", "--compact-summary", "--find-renames", "--no-color", "--"}, paths...)...)
}

// showStaged shows the staged diff on the terminal, through git's pager.
func (g gitRepo) showStaged(paths ...string) error {
	cmd := exec.Command("git", append([]string{"-C", g.dir, "diff", "--cached", "--find-renames", "--"}, paths...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	return cmd.Run()
}

// commitStaged commits files as they are staged, and leaves whatever else is staged where it
// is. Whether the commit is signed is up to git's own settings.
func (g gitRepo) commitStaged(message string, files ...string) error {
	if err := g.interactive(append([]string{"--literal-pathspecs", "commit", "-q", "-m", message, "--"}, files...)...); err != nil {
		return errors.New("git couldn't commit this, and says why above")
	}

	return nil
}

// pushed reports whether origin's branch has the commit checked out here.
func (g gitRepo) pushed(branch string) bool {
	if _, err := g.run("fetch", "-q", "origin", branch); err != nil {
		return false // not there, or origin out of reach: pushing tells
	}

	_, err := g.run("merge-base", "--is-ancestor", "HEAD", "FETCH_HEAD")

	return err == nil
}

// push pushes branch to origin, with the terminal attached for a passphrase or a touch.
// The forge's "create a pull request" hint is left out: Thyra follows the branch itself,
// so a branch of its own needs no pull request. Every other line of the remote is kept.
func (g gitRepo) push(branch string) error {
	cmd := exec.Command("git", "-C", g.dir, "push", "-q", "-u", "origin", branch)

	f := &pushFilter{w: os.Stderr}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, f

	err := cmd.Run()
	f.flush()

	if err != nil {
		return fmt.Errorf("git couldn't push %s to origin, and says why above", branch)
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

func orDefault(s, def string) string {
	if s == "" {
		return def
	}

	return s
}

// fluxURL is the address Flux fetches a repository from. Flux takes only http(s):// and
// ssh:// URLs, never git's scp-like git@host:owner/repo, and over SSH it needs a deploy
// key Thyra doesn't make. The pull secret Thyra writes is a token, which is https: so an
// SSH remote becomes https://host/owner/repo.
func fluxURL(remote string) string {
	remote = strings.TrimSpace(remote)

	var host, path string

	switch {
	case strings.HasPrefix(remote, "http://"), strings.HasPrefix(remote, "https://"):
		return remote
	case strings.Contains(remote, "://"):
		u, err := url.Parse(remote)
		if err != nil || (u.Scheme != "ssh" && u.Scheme != "git+ssh" && u.Scheme != "git") {
			return remote
		}

		host, path = u.Hostname(), u.Path
	default:
		// [user@]host:path, as long as no slash comes before the colon (git's rule).
		i := strings.Index(remote, ":")
		if i < 0 || strings.Contains(remote[:i], "/") {
			return remote
		}

		host, path = remote[:i], remote[i+1:]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
	}

	if host == "" || path == "" {
		return remote
	}

	return "https://" + host + "/" + strings.TrimPrefix(path, "/")
}
