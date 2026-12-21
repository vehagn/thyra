// Package gittest makes throwaway git repositories with SSH- or OpenPGP-signed commits,
// for tests.
package gittest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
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

// PGPSigner signs commits the way git does with gpg.format=openpgp (the default).
// Later dates the signature after the commit, as a slow gpg-agent or a passphrase prompt
// does.
type PGPSigner struct {
	Entity *openpgp.Entity
	Later  time.Duration
}

// Sign returns an armored detached OpenPGP signature.
func (s PGPSigner) Sign(_ context.Context, m io.Reader) ([]byte, error) {
	var buf bytes.Buffer
	cfg := &packet.Config{Time: func() time.Time { return time.Now().Add(s.Later) }}
	if err := openpgp.ArmoredDetachSign(&buf, s.Entity, m, cfg); err != nil {
		return nil, err
	}

	return buf.Bytes(), nil
}

// NewPGPKey makes an OpenPGP key for email and returns it with its armored public key.
func NewPGPKey(t testing.TB, email string) (*openpgp.Entity, string) {
	t.Helper()

	e, err := openpgp.NewEntity("Test", "", email, &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer

	w, err := armor.Encode(&buf, openpgp.PublicKeyType, nil)
	if err != nil {
		t.Fatal(err)
	}

	if err := e.Serialize(w); err != nil {
		t.Fatal(err)
	}

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	return e, buf.String() + "\n"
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

	if key == nil {
		return r.CommitSigned(msg, nil, files)
	}

	return r.CommitSigned(msg, Signer{key}, files)
}

// CommitSigned is Commit with any signer (nil: unsigned).
func (r *Repo) CommitSigned(msg string, signer git.Signer, files map[string]string) string {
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
	opts.Signer = signer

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

// PGPKeysFile writes armored public keys to a file and returns its path.
func PGPKeysFile(t testing.TB, keys ...string) string {
	t.Helper()

	p := filepath.Join(t.TempDir(), "allowed_pgp_keys.asc")
	if err := os.WriteFile(p, []byte(strings.Join(keys, "")), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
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
