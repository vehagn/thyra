package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/gittest"
)

func TestHead(t *testing.T) {
	for _, format := range []string{"sha1", "sha256"} {
		t.Run(format, func(t *testing.T) {
			ctx := context.Background()
			r := gittest.New(t, format)
			s := &Source{Dir: r.Dir, Branch: "main"}

			if _, err := s.Head(ctx); err == nil || !strings.Contains(err.Error(), "doesn't have any commits yet") {
				t.Fatalf("no commits: %v", err)
			}

			first := r.Commit("first", map[string]string{"machineconfig/machines.yaml": "machines: []\n"})

			head, err := s.Head(ctx)
			if err != nil {
				t.Fatal(err)
			}

			if head.Hash != first || head.Subject != "first" || head.Author != "Test" || head.Committed.IsZero() {
				t.Fatalf("head: %+v", head)
			}

			// Not committed: not there.
			if err := os.WriteFile(filepath.Join(r.Dir, "machineconfig", "draft.yaml"), []byte("a: 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			second := r.Commit("second", map[string]string{"machineconfig/common/a.yaml": "a: 1\n"})

			// Another worktree of the repository sees the same branch.
			tree := filepath.Join(t.TempDir(), "tree")
			if out, err := exec.Command("git", "-C", r.Dir, "worktree", "add", "-q", "-b", "other", tree).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}

			for _, dir := range []string{r.Dir, tree} {
				s := &Source{Dir: dir, Branch: "main"}

				if head, err = s.Head(ctx); err != nil {
					t.Fatal(err)
				}

				if head.Hash != second {
					t.Errorf("head %s, want %s", head.Hash, second)
				}

				for path, file := range map[string]string{"machineconfig": "common/a.yaml", "./machineconfig/": "common/a.yaml", ".": "machineconfig/common/a.yaml"} {
					dest := filepath.Join(t.TempDir(), "tree")
					if err := s.Extract(ctx, head, path, dest); err != nil {
						t.Fatal(err)
					}

					if b, _ := os.ReadFile(filepath.Join(dest, file)); string(b) != "a: 1\n" {
						t.Errorf("extracted from %s: %q", path, b)
					}

					if _, err := os.Stat(filepath.Join(dest, "draft.yaml")); !errors.Is(err, os.ErrNotExist) {
						t.Errorf("a file that isn't committed was extracted: %v", err)
					}
				}
			}

			if why, err := s.Rewritten(ctx, head, first); why != "" || err != nil {
				t.Errorf("forwards: %q, %v", why, err)
			}

			// Back to the first commit, behind what was applied. Or that one is gone altogether.
			r.Reset(first)

			if head, err = s.Head(ctx); err != nil {
				t.Fatal(err)
			}

			for _, applied := range []string{second, strings.Repeat("0a", len(second)/2)} {
				if why, err := s.Rewritten(ctx, head, applied); !strings.Contains(why, "the last synced commit") || err != nil {
					t.Errorf("backwards: %q, %v", why, err)
				}
			}
		})
	}
}
