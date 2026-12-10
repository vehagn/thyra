// Package gittest makes throwaway git repositories with SSH-signed commits, for tests.
package gittest

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/plumbing"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/hiddeco/sshsig"
	"golang.org/x/crypto/ssh"
)

// Signer signs commits the way git does with gpg.format=ssh.
type Signer struct{ Key ssh.Signer }

// Sign returns an armored SSH signature in the git namespace.
func (s Signer) Sign(_ context.Context, m io.Reader) ([]byte, error) {
	sig, err := sshsig.Sign(m, s.Key, sshsig.HashSHA512, "git")
	if err != nil {
		return nil, err
	}

	return sshsig.Armor(sig), nil
}

// NewKey makes an ed25519 key and returns it with its authorized_keys line.
func NewKey(t testing.TB) (ssh.Signer, string) {
	t.Helper()

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	return signer, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
}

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

	// Unsigned test commits stay unsigned whatever the machine's git config says.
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

// Commit writes files (path → contents; empty contents deletes the file) and commits,
// signed when key is set. It returns the commit hash.
func (r *Repo) Commit(msg string, key ssh.Signer, files map[string]string) string {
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
	if key != nil {
		opts.Signer = Signer{key}
	}

	h, err := wt.Commit(msg, opts)
	if err != nil {
		r.t.Fatal(err)
	}

	return h.String()
}

// Reset points main at hash, as a force-push would.
func (r *Repo) Reset(hash string) {
	r.t.Helper()

	ref := plumbing.NewHashReference(plumbing.NewBranchReferenceName("main"), plumbing.NewHash(hash))
	if err := r.repo.Storer.SetReference(ref); err != nil {
		r.t.Fatal(err)
	}
}

// SignersFile writes an allowed_signers file and returns its path.
func SignersFile(t testing.TB, lines ...string) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "allowed_signers")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
}
