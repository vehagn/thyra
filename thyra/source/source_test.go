package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"

	"github.com/vehagn/thyra/thyra/internal/gittest"
)

func newSource(t *testing.T, repo string, signers ...string) *Source {
	t.Helper()

	list, err := LoadSigners(gittest.SignersFile(t, signers...))
	if err != nil {
		t.Fatal(err)
	}

	s := &Source{Repo: repo, Branch: "main", Signers: list}
	t.Cleanup(func() { s.Close() })

	return s
}

func TestHead(t *testing.T) {
	for _, format := range []formatcfg.ObjectFormat{formatcfg.SHA1, formatcfg.SHA256} {
		t.Run(string(format), func(t *testing.T) {
			ctx := context.Background()
			key, pub := gittest.NewKey(t)
			other, _ := gittest.NewKey(t)

			r := gittest.New(t, format)
			first := r.Commit("first", key, map[string]string{"talos/machines.yaml": "machines: []\n"})
			s := newSource(t, r.Dir, `vegard@example.com namespaces="git" `+pub)

			head, err := s.Head(ctx, "")
			if err != nil {
				t.Fatal(err)
			}

			if head.Hash != first || head.Signer != "vegard@example.com" || head.Subject != "first" {
				t.Fatalf("head: %+v", head)
			}

			second := r.Commit("unsigned", nil, map[string]string{"README.md": "hi\n"})
			if _, err := s.Head(ctx, first); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not signed") {
				t.Errorf("unsigned commit: %v", err)
			}

			r.Commit("someone else", other, nil)
			if _, err := s.Head(ctx, first); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not in allowed_signers") {
				t.Errorf("unknown key: %v", err)
			}

			third := r.Commit("signed again", key, map[string]string{"talos/common/a.yaml": "a: 1\n"})

			head, err = s.Head(ctx, first)
			if err != nil {
				t.Fatal(err)
			}

			if head.Hash != third {
				t.Errorf("head %s, want %s", head.Hash, third)
			}

			if changed, _ := s.Changed(head, second, "talos"); !changed {
				t.Error("talos/ changed since the unsigned commit")
			}

			if changed, _ := s.Changed(head, third, "talos"); changed {
				t.Error("same commit is unchanged")
			}

			dest := filepath.Join(t.TempDir(), "talos")
			if err := s.Extract(head, "talos", dest); err != nil {
				t.Fatal(err)
			}

			if b, _ := os.ReadFile(filepath.Join(dest, "common", "a.yaml")); string(b) != "a: 1\n" {
				t.Errorf("extracted: %q", b)
			}

			// Back to the first commit: signed, but behind what was applied.
			r.Reset(first)

			if _, err := s.Head(ctx, third); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "descend") {
				t.Errorf("backwards: %v", err)
			}
		})
	}
}

func TestNamespace(t *testing.T) {
	key, pub := gittest.NewKey(t)
	r := gittest.New(t, formatcfg.SHA1)
	r.Commit("first", key, nil)

	// The key may sign files, not git commits.
	s := newSource(t, r.Dir, `vegard@example.com namespaces="file" `+pub)
	if _, err := s.Head(context.Background(), ""); !errors.Is(err, ErrRefused) {
		t.Errorf("wrong namespace accepted: %v", err)
	}
}

func TestLoadSignersRejectsBadLines(t *testing.T) {
	_, pub := gittest.NewKey(t)

	if _, err := LoadSigners(gittest.SignersFile(t, "vegard@example.com "+pub, "garbage")); err == nil {
		t.Error("a bad line should be an error")
	}

	if _, err := LoadSigners(gittest.SignersFile(t, "# only a comment")); err == nil {
		t.Error("no signers should be an error")
	}
}

// plan and status fetch while a sync does, each in its own process with the same cache.
func TestConcurrentFetches(t *testing.T) {
	ctx := context.Background()
	key, pub := gittest.NewKey(t)
	r := gittest.New(t, formatcfg.SHA256)
	cache := filepath.Join(t.TempDir(), "git")

	sources := make([]*Source, 4)
	for i := range sources {
		sources[i] = newSource(t, r.Dir, `vegard@example.com namespaces="git" `+pub)
		sources[i].CacheDir = cache
	}

	for round := range 10 {
		want := r.Commit(fmt.Sprintf("round %d", round), key, map[string]string{"a.yaml": fmt.Sprintf("a: %d\n", round)})

		var wg sync.WaitGroup
		errs := make([]error, len(sources))
		for i, s := range sources {
			wg.Go(func() {
				head, err := s.Head(ctx, "")
				if err == nil && head.Hash != want {
					err = fmt.Errorf("head %s, want %s", head.Hash, want)
				}
				errs[i] = err
			})
		}
		wg.Wait()

		if err := errors.Join(errs...); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}
}
