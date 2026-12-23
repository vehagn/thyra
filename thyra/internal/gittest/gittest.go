// Package gittest makes throwaway git repositories, for tests.
package gittest

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Repo is a repository with a worktree, on branch main.
type Repo struct {
	t   testing.TB
	Dir string
}

// New makes an empty repository in a temporary folder, with object names in format: sha1 or
// sha256.
func New(t testing.TB, format string) *Repo {
	t.Helper()

	r := &Repo{t: t, Dir: t.TempDir()}
	r.git("init", "-q", "-b", "main", "--object-format="+format)

	// Test commits are unsigned whatever the machine's git config says.
	for k, v := range map[string]string{"user.name": "Test", "user.email": "test@example.com", "commit.gpgsign": "false"} {
		r.git("config", k, v)
	}

	return r
}

// Commit writes files (path → contents; empty contents deletes the file) and commits. It
// returns the commit hash.
func (r *Repo) Commit(msg string, files map[string]string) string {
	r.t.Helper()

	for name, contents := range files {
		if contents == "" {
			r.git("rm", "-q", "--", name)

			continue
		}

		p := filepath.Join(r.Dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
			r.t.Fatal(err)
		}

		r.git("add", "--", name)
	}

	r.git("commit", "-q", "--allow-empty", "-m", msg)

	return r.Head()
}

// Head is the hash of main's head.
func (r *Repo) Head() string {
	r.t.Helper()

	return r.git("rev-parse", "main")
}

// Reset points main at hash, as a force-push would.
func (r *Repo) Reset(hash string) {
	r.t.Helper()
	r.git("update-ref", "refs/heads/main", hash)
}

func (r *Repo) git(args ...string) string {
	r.t.Helper()

	out, err := exec.Command("git", append([]string{"-C", r.Dir}, args...)...).CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return strings.TrimSpace(string(out))
}
