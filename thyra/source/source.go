// Package source follows one branch of a git repository and hands out its head commit only
// when that commit carries an SSH signature from a trusted key.
//
// Thyra acts on what is in git, so this is the gate in front of everything else: an
// unsigned commit, a commit signed by an unknown key, or a branch that moved backwards
// is refused with a reason, never applied.
package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/object"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
	"github.com/hiddeco/sshsig"
	"github.com/hiddeco/sshsig/allowedsigners"
)

// Namespace is the SSH signature namespace git signs commits in.
const Namespace = "git"

// ErrRefused wraps every reason a commit is not trusted, so callers can tell a refusal
// from a failure to fetch.
var ErrRefused = errors.New("refused")

// Source is one branch of one repository, plus the keys allowed to sign it.
type Source struct {
	// Repo is a URL (https://, ssh://, file://) or a local path.
	Repo string
	// Branch is followed; its head is the commit Thyra acts on.
	Branch string
	// Token reads a private repository over https: a read-only access token, sent as
	// the password of HTTP basic authentication with User (default "git") as the name.
	// It is never sent over anything but https.
	Token, User string
	// Signers is the parsed allowed_signers file.
	Signers allowedsigners.List
	// CacheDir holds a bare clone between fetches. Empty keeps it in a temporary folder
	// that is removed on Close.
	CacheDir string

	repo    *git.Repository
	tempDir string
	// extraClient adds transport options in tests.
	extraClient []client.Option
}

// Commit is a verified head commit.
type Commit struct {
	Hash      string    `json:"hash"`
	Subject   string    `json:"subject"`
	Author    string    `json:"author"`
	Committed time.Time `json:"committed"`
	// Signer is the allowed_signers principal that signed it.
	Signer string `json:"signer"`

	commit *object.Commit
}

// LoadSigners reads an allowed_signers file (the format of git's gpg.ssh.allowedSignersFile
// and ssh-keygen -Y verify). Any line that doesn't parse is an error, so a typo can't
// quietly drop a key.
func LoadSigners(file string) (allowedsigners.List, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}

	list, err := allowedsigners.ParseAll(bytes.NewReader(data), nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	if len(list) == 0 {
		return nil, fmt.Errorf("%s: no signers", file)
	}

	return list, nil
}

// Head fetches the branch and returns its head commit if it is signed by an allowed
// signer and, when after is set, descends from after. A refusal wraps ErrRefused.
func (s *Source) Head(ctx context.Context, after string) (*Commit, error) {
	if err := s.fetch(ctx); err != nil {
		return nil, err
	}

	ref, err := s.repo.Reference(plumbing.NewRemoteReferenceName("origin", s.Branch), true)
	if err != nil {
		return nil, fmt.Errorf("branch %s: %w", s.Branch, err)
	}

	c, err := s.repo.CommitObject(ref.Hash())
	if err != nil {
		return nil, err
	}

	head := &Commit{
		Hash:      c.Hash.String(),
		Subject:   strings.SplitN(c.Message, "\n", 2)[0],
		Author:    c.Author.Name,
		Committed: c.Committer.When.UTC(),
		commit:    c,
	}

	if head.Signer, err = s.verify(c); err != nil {
		return head, fmt.Errorf("%w: %s: %w", ErrRefused, short(head.Hash), err)
	}

	if after != "" && after != head.Hash {
		if err := s.descends(c, after); err != nil {
			return head, fmt.Errorf("%w: %s: %w", ErrRefused, short(head.Hash), err)
		}
	}

	return head, nil
}

// Changed reports whether any file under dir differs between commit from and the head.
// A missing from (a commit Thyra no longer has) counts as changed.
func (s *Source) Changed(head *Commit, from, dir string) (bool, error) {
	if from == "" || from == head.Hash {
		return from == "", nil
	}

	old, err := s.repo.CommitObject(plumbing.NewHash(from))
	if err != nil {
		return true, nil //nolint:nilerr // unknown old commit: treat as changed
	}

	a, err := subtreeHash(old, dir)
	if err != nil {
		return false, err
	}

	b, err := subtreeHash(head.commit, dir)
	if err != nil {
		return false, err
	}

	return a != b, nil
}

// Extract writes the files under dir in the commit to dest, which must not exist yet.
func (s *Source) Extract(head *Commit, dir, dest string) error {
	tree, err := head.commit.Tree()
	if err != nil {
		return err
	}

	sub, err := tree.Tree(dir)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}

	return sub.Files().ForEach(func(f *object.File) error {
		if !f.Mode.IsFile() {
			return nil
		}

		name := filepath.Join(dest, filepath.FromSlash(f.Name))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}

		r, err := f.Reader()
		if err != nil {
			return err
		}
		defer r.Close()

		out, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}

		if _, err := io.Copy(out, r); err != nil {
			out.Close()

			return err
		}

		return out.Close()
	})
}

// Close removes the temporary clone, if any.
func (s *Source) Close() error {
	if s.tempDir == "" {
		return nil
	}

	return os.RemoveAll(s.tempDir)
}

func (s *Source) fetch(ctx context.Context) error {
	// plan and status read the repo while a sync runs, so two processes can fetch into
	// the same cache at once. go-git then fails with "reference has changed
	// concurrently", so fetches into a cache take turns.
	if s.CacheDir != "" {
		unlock, err := lockCache(ctx, s.CacheDir+".lock")
		if err != nil {
			return err
		}
		defer unlock()
	}

	if s.repo == nil {
		if err := s.open(ctx); err != nil {
			return err
		}
	}

	spec := config.RefSpec(fmt.Sprintf("+refs/heads/%s:refs/remotes/origin/%s", s.Branch, s.Branch))

	err := s.repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: "origin", RefSpecs: []config.RefSpec{spec}, Force: true, ClientOptions: s.clientOptions(),
	})
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return fmt.Errorf("fetch %s: %w", s.Repo, err)
	}

	return nil
}

// open reuses the bare clone in CacheDir, or makes one. A clone, rather than init and
// fetch, lets go-git pick up the repository's object format (SHA-1 or SHA-256).
func (s *Source) open(ctx context.Context) error {
	dir := s.CacheDir
	if dir == "" {
		tmp, err := os.MkdirTemp("", "thyra-git-")
		if err != nil {
			return err
		}

		s.tempDir, dir = tmp, filepath.Join(tmp, "repo")
	}

	if r, err := git.PlainOpen(dir); err == nil {
		if remote, err := r.Remote("origin"); err == nil && remote.Config().URLs[0] == s.url() {
			s.repo = r

			return nil
		}
		// Another repository was cached here: start over.
		if err := os.RemoveAll(dir); err != nil {
			return err
		}
	} else if !errors.Is(err, git.ErrRepositoryNotExists) {
		return err
	}

	r, err := git.PlainCloneContext(ctx, dir, &git.CloneOptions{
		URL:           s.url(),
		ReferenceName: plumbing.NewBranchReferenceName(s.Branch),
		SingleBranch:  true,
		Bare:          true,
		Tags:          plumbing.NoTags,
		ClientOptions: s.clientOptions(),
	})
	if err != nil {
		os.RemoveAll(dir)

		return fmt.Errorf("clone %s: %w", s.Repo, err)
	}

	s.repo = r

	return nil
}

// clientOptions authenticates with Token, over https only.
func (s *Source) clientOptions() []client.Option {
	if s.Token == "" || !strings.HasPrefix(s.Repo, "https://") {
		return s.extraClient
	}

	user := s.User
	if user == "" {
		user = "git"
	}

	return append([]client.Option{client.WithHTTPAuth(&githttp.BasicAuth{Username: user, Password: s.Token})}, s.extraClient...)
}

// url turns a local path into an absolute one, since go-git reads a relative path
// against its own working directory.
func (s *Source) url() string {
	if strings.Contains(s.Repo, "://") || strings.HasPrefix(s.Repo, "git@") {
		return s.Repo
	}

	if abs, err := filepath.Abs(s.Repo); err == nil {
		return abs
	}

	return s.Repo
}

// verify checks the commit's SSH signature the way git verify-commit does with
// gpg.ssh.allowedSignersFile: find the principals the key may sign as, and accept the
// first one the signature verifies for. Validity windows are read at the committer time.
func (s *Source) verify(c *object.Commit) (string, error) {
	if c.Signature == "" {
		return "", errors.New("not signed")
	}

	if !strings.Contains(c.Signature, "BEGIN SSH SIGNATURE") {
		return "", errors.New("not an SSH signature (only SSH-signed commits are accepted)")
	}

	sig, err := sshsig.Unarmor([]byte(c.Signature))
	if err != nil {
		return "", fmt.Errorf("signature: %w", err)
	}

	encoded := &plumbing.MemoryObject{}
	if err := c.EncodeWithoutSignature(encoded); err != nil {
		return "", err
	}

	at := c.Committer.When

	principals, err := s.Signers.FindPrincipals(sig.PublicKey, at)
	if err != nil || len(principals) == 0 {
		return "", errors.New("signed by a key that is not in allowed_signers")
	}

	var errs []error

	for _, p := range principals {
		msg, err := encoded.Reader()
		if err != nil {
			return "", err
		}

		res, err := sshsig.VerifyAllowed(msg, sig, sshsig.VerifyOptions{
			AllowedSigners: s.Signers,
			Principal:      p,
			Namespace:      Namespace,
			Time:           at,
		})
		msg.Close()

		if err == nil {
			return res.Principal, nil
		}

		errs = append(errs, err)
	}

	return "", fmt.Errorf("bad signature: %w", errors.Join(errs...))
}

// descends refuses a head that doesn't have after in its history: the branch was reset
// or force-pushed to something older, and following it would undo applied changes.
func (s *Source) descends(head *object.Commit, after string) error {
	prev, err := s.repo.CommitObject(plumbing.NewHash(after))
	if err != nil {
		return fmt.Errorf("the last applied commit %s is no longer in the branch's history (force-push?)", short(after))
	}

	ok, err := prev.IsAncestor(head)
	if err != nil {
		return err
	}

	if !ok {
		return fmt.Errorf("does not descend from the last applied commit %s (force-push or reset?)", short(after))
	}

	return nil
}

func subtreeHash(c *object.Commit, dir string) (plumbing.Hash, error) {
	tree, err := c.Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	entry, err := tree.FindEntry(path.Clean(dir))
	if errors.Is(err, object.ErrEntryNotFound) || errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, fs.ErrNotExist) {
		return plumbing.ZeroHash, nil
	}

	if err != nil {
		return plumbing.ZeroHash, err
	}

	return entry.Hash, nil
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}

	return hash
}

// lockCache takes an exclusive flock on file, waiting until ctx ends, and returns its
// release. The lock goes with the process, so a crash never leaves it held.
func lockCache(ctx context.Context, file string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}

	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}

	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck // closing releases it too
				f.Close()
			}, nil
		}

		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()

			return nil, fmt.Errorf("lock %s: %w", file, err)
		}

		select {
		case <-ctx.Done():
			f.Close()

			return nil, fmt.Errorf("lock %s: %w", file, ctx.Err())
		case <-time.After(100 * time.Millisecond):
		}
	}
}
