// Package gittest makes throwaway git repositories, for tests.
package gittest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
)

// Repo is a repository with a worktree, on branch main.
type Repo struct {
	t    testing.TB
	Dir  string
	repo *git.Repository
}

// New makes an empty repository in a temporary folder.
func New(t testing.TB, format formatcfg.ObjectFormat) *Repo {
	t.Helper()

	dir := t.TempDir()

	r, err := git.PlainInit(dir, false, git.WithObjectFormat(format), git.WithDefaultBranch(plumbing.NewBranchReferenceName("main")))
	if err != nil {
		t.Fatal(err)
	}

	// Test commits are unsigned whatever the machine's git config says.
	cfg, err := r.Config()
	if err != nil {
		t.Fatal(err)
	}

	cfg.Raw.Section("commit").SetOption("gpgsign", "false")

	if err := r.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}

	return &Repo{t: t, Dir: dir, repo: r}
}

// Commit writes files (path → contents; empty contents deletes the file) and commits. It
// returns the commit hash.
func (r *Repo) Commit(msg string, files map[string]string) string {
	r.t.Helper()

	wt, err := r.repo.Worktree()
	if err != nil {
		r.t.Fatal(err)
	}

	for name, contents := range files {
		if contents == "" {
			if _, err := wt.Remove(name); err != nil {
				r.t.Fatal(err)
			}

			continue
		}

		p := filepath.Join(r.Dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(contents), 0o644); err != nil {
			r.t.Fatal(err)
		}

		if _, err := wt.Add(name); err != nil {
			r.t.Fatal(err)
		}
	}

	opts := &git.CommitOptions{
		Author:            &object.Signature{Name: "Test", Email: "test@example.com", When: time.Now()},
		AllowEmptyCommits: true,
	}

	h, err := wt.Commit(msg, opts)
	if err != nil {
		r.t.Fatal(err)
	}

	return h.String()
}

// Head is the hash of main's head.
func (r *Repo) Head() string {
	r.t.Helper()

	ref, err := r.repo.Head()
	if err != nil {
		r.t.Fatal(err)
	}

	return ref.Hash().String()
}

// Reset points main at hash, as a force-push would.
func (r *Repo) Reset(hash string) {
	r.t.Helper()

	ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), plumbing.NewHash(hash))
	if err := r.repo.Storer.SetReference(ref); err != nil {
		r.t.Fatal(err)
	}
}
