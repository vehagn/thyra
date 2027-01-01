// Package source reads the head commit of a branch from the checkout that Thyra runs in.
//
// Thyra acts on what is committed, never on the working tree. It asks git itself, which knows
// about worktrees and every object format.
package source

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Source is one branch of a checkout.
type Source struct {
	// Dir is the checkout, and Branch the one whose head Thyra acts on.
	Dir, Branch string
}

// Commit is a head commit.
type Commit struct {
	Hash      string
	Subject   string
	Author    string
	Committed time.Time
}

// Head returns the branch's head commit.
func (s *Source) Head(ctx context.Context) (*Commit, error) {
	if _, err := s.git(ctx, "rev-parse", "--verify", "-q", s.ref()); err != nil {
		if _, err := s.git(ctx, "rev-parse", "--git-dir"); err != nil {
			return nil, err
		}

		return nil, fmt.Errorf("the branch %s doesn't have any commits yet, and we only use what's committed. thyra bootstrap creates the first commit for you", s.Branch)
	}

	out, err := s.git(ctx, "log", "-1", "--no-show-signature", "--format=%H%x00%s%x00%an%x00%cI", s.ref(), "--")
	if err != nil {
		return nil, err
	}

	f := strings.Split(strings.TrimSpace(string(out)), "\x00")
	if len(f) != 4 {
		return nil, fmt.Errorf("couldn't read the last commit on %s", s.Branch)
	}

	at, err := time.Parse(time.RFC3339, f[3])
	if err != nil {
		return nil, err
	}

	return &Commit{Hash: f[0], Subject: f[1], Author: f[2], Committed: at.UTC()}, nil
}

// Rewritten says why head doesn't follow the commit after: the branch was amended, rebased, or
// reset, so what was applied may be undone. It is empty when head does.
func (s *Source) Rewritten(ctx context.Context, head *Commit, after string) (string, error) {
	if after == "" || after == head.Hash {
		return "", nil
	}

	_, err := s.git(ctx, "merge-base", "--is-ancestor", after, head.Hash)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && (exit.ExitCode() == 1 || exit.ExitCode() == 128) { // 128: it's gone
		return fmt.Sprintf("the last synced commit, %s, is no longer in %s. It might have been amended, rebased, or reset", after[:min(len(after), 12)], s.Branch), nil
	}

	return "", err
}

// Extract writes the files under dir in the commit to dest.
func (s *Source) Extract(ctx context.Context, head *Commit, dir, dest string) error {
	out, err := s.git(ctx, "archive", "--format=tar", treeOf(head, dir))
	if err != nil {
		return fmt.Errorf("couldn't read %s from the last commit: %w", dir, err)
	}

	for r := tar.NewReader(bytes.NewReader(out)); ; {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}

		if err != nil {
			return err
		}

		if h.Typeflag != tar.TypeReg {
			continue
		}

		if !filepath.IsLocal(h.Name) {
			return fmt.Errorf("%s isn't a path in %s", h.Name, dir)
		}

		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}

		name := filepath.Join(dest, filepath.FromSlash(h.Name))
		if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
			return err
		}

		if err := os.WriteFile(name, data, 0o600); err != nil {
			return err
		}
	}
}

// File is a file in the commit, or nil if it isn't there.
func (s *Source) File(ctx context.Context, head *Commit, name string) ([]byte, error) {
	entry, err := s.git(ctx, "ls-tree", "--full-tree", head.Hash, "--", ":(literal)"+name)
	if err != nil || len(entry) == 0 {
		return nil, err
	}

	if !bytes.HasPrefix(entry, []byte("100")) {
		return nil, fmt.Errorf("%s is committed as a link, and we only read files", name)
	}

	return s.git(ctx, "cat-file", "blob", head.Hash+":"+name)
}

// LeftOut are the files of the commit that Extract didn't put in dest, since git archive leaves out
// links, and what .gitattributes marks as export-ignore.
func (s *Source) LeftOut(ctx context.Context, head *Commit, dir, dest string) ([]string, error) {
	out, err := s.git(ctx, "ls-tree", "-r", "--full-tree", "--name-only", "-z", treeOf(head, dir))
	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00"), func(name string) bool {
		_, err := os.Lstat(filepath.Join(dest, filepath.FromSlash(name)))

		return err == nil
	}), nil
}

// treeOf is a folder in a commit, as git names it.
func treeOf(head *Commit, dir string) string {
	return head.Hash + ":" + path.Clean("/" + filepath.ToSlash(dir))[1:] // empty is the whole repository
}

func (s *Source) ref() string { return "refs/heads/" + s.Branch }

func (s *Source) git(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", s.Dir}, args...)...)

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}

	return out, nil
}
