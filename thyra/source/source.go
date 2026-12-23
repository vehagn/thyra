// Package source follows one branch of a git repository and hands out its head commit.
//
// Thyra acts on what is committed, never on the working tree. A branch that moved
// backwards, off the commit applied last, is refused with a reason: following it would undo
// what was applied.
package source

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	git "github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	"github.com/go-git/go-git/v6/plumbing"
	"github.com/go-git/go-git/v6/plumbing/client"
	"github.com/go-git/go-git/v6/plumbing/object"
	"github.com/go-git/go-git/v6/plumbing/transport"
	githttp "github.com/go-git/go-git/v6/plumbing/transport/http"
)

// ErrRefused wraps the reason a head commit is not followed, so callers can tell a refusal
// from a failure to fetch.
var ErrRefused = errors.New("refused")

// Source is one branch of one repository.
type Source struct {
	// Repo is a URL (https://, ssh://, file://) or a local path.
	Repo string
	// Branch is followed; its head is the commit Thyra acts on.
	Branch string
	// Token reads a private repository over https: a read-only access token, sent as
	// the password of HTTP basic authentication with User (default "git") as the name.
	// It is never sent over anything but https.
	Token, User string
	// CacheDir holds a bare clone between fetches. Empty keeps it in a temporary folder
	// that is removed on Close.
	CacheDir string

	repo    *git.Repository
	tempDir string
	// extraClient adds transport options in tests.
	extraClient []client.Option
}

// Commit is a head commit.
type Commit struct {
	Hash      string    `json:"hash"`
	Subject   string    `json:"subject"`
	Author    string    `json:"author"`
	Committed time.Time `json:"committed"`

	commit *object.Commit
}

// Head fetches the branch and returns its head commit if, when after is set, it descends
// from after. A refusal wraps ErrRefused.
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

	if after != "" && after != head.Hash {
		if err := s.descends(c, after); err != nil {
			return head, fmt.Errorf("%w: %s: %w", ErrRefused, short(head.Hash), err)
		}
	}

	return head, nil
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
	if errors.Is(err, transport.ErrEmptyRemoteRepository) {
		os.RemoveAll(dir)

		return fmt.Errorf("the branch %s doesn't have any commits yet, and we only use what's committed. thyra bootstrap creates the first commit for you", s.Branch)
	}

	if err != nil {
		os.RemoveAll(dir)

		return fmt.Errorf("couldn't clone %s: %w", s.Repo, err)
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

// descends refuses a head that doesn't have after in its history: the branch was reset
// or force-pushed to something older, and following it would undo applied changes.
func (s *Source) descends(head *object.Commit, after string) error {
	gone := fmt.Errorf("the last synced commit, %s, is no longer in %s. It might have been amended, rebased, or reset", short(after), s.Branch)

	prev, err := s.repo.CommitObject(plumbing.NewHash(after))
	if err != nil {
		return gone
	}

	ok, err := prev.IsAncestor(head)
	if err != nil {
		return err
	}

	if !ok {
		return gone
	}

	return nil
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
