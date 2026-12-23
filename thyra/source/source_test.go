package source

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/go-git/go-git/v6/plumbing/client"
	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"

	"github.com/vehagn/thyra/thyra/internal/gittest"
)

func newSource(t *testing.T, repo string) *Source {
	t.Helper()

	s := &Source{Repo: repo, Branch: "main"}
	t.Cleanup(func() { s.Close() })

	return s
}

func TestHead(t *testing.T) {
	for _, format := range []formatcfg.ObjectFormat{formatcfg.SHA1, formatcfg.SHA256} {
		t.Run(string(format), func(t *testing.T) {
			ctx := context.Background()
			r := gittest.New(t, format)
			first := r.Commit("first", map[string]string{"machineconfig/machines.yaml": "machines: []\n"})
			s := newSource(t, r.Dir)

			head, err := s.Head(ctx, "")
			if err != nil {
				t.Fatal(err)
			}

			if head.Hash != first || head.Subject != "first" {
				t.Fatalf("head: %+v", head)
			}

			// Not committed: not there.
			if err := os.WriteFile(filepath.Join(r.Dir, "machineconfig", "draft.yaml"), []byte("a: 0\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			second := r.Commit("second", map[string]string{"machineconfig/common/a.yaml": "a: 1\n"})

			head, err = s.Head(ctx, first)
			if err != nil {
				t.Fatal(err)
			}

			if head.Hash != second {
				t.Errorf("head %s, want %s", head.Hash, second)
			}

			dest := filepath.Join(t.TempDir(), "machineconfig")
			if err := s.Extract(head, "machineconfig", dest); err != nil {
				t.Fatal(err)
			}

			if b, _ := os.ReadFile(filepath.Join(dest, "common", "a.yaml")); string(b) != "a: 1\n" {
				t.Errorf("extracted: %q", b)
			}

			if _, err := os.Stat(filepath.Join(dest, "draft.yaml")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a file that isn't committed was extracted: %v", err)
			}

			// Back to the first commit, behind what was applied.
			r.Reset(first)

			if _, err := s.Head(ctx, second); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "the last synced commit") {
				t.Errorf("backwards: %v", err)
			}
		})
	}
}

// plan and status fetch while a sync does, each in its own process with the same cache.
func TestConcurrentFetches(t *testing.T) {
	ctx := context.Background()
	r := gittest.New(t, formatcfg.SHA256)
	cache := filepath.Join(t.TempDir(), "git")

	sources := make([]*Source, 4)
	for i := range sources {
		sources[i] = newSource(t, r.Dir)
		sources[i].CacheDir = cache
	}

	for round := range 10 {
		want := r.Commit(fmt.Sprintf("round %d", round), map[string]string{"a.yaml": fmt.Sprintf("a: %d\n", round)})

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

// A private repository: the token goes out as HTTP basic authentication over https, and
// never over plain http.
func TestToken(t *testing.T) {
	var (
		mu   sync.Mutex
		seen []string
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, _ := r.BasicAuth()

		mu.Lock()
		seen = append(seen, user+":"+pass)
		mu.Unlock()

		w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
		http.Error(w, "no", http.StatusUnauthorized)
	})

	for _, tc := range []struct {
		name   string
		server *httptest.Server
		want   bool
	}{
		{"https", httptest.NewTLSServer(handler), true},
		{"http", httptest.NewServer(handler), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer tc.server.Close()

			seen = nil

			s := newSource(t, tc.server.URL+"/cluster.git")
			s.Token, s.extraClient = "s3cret", []client.Option{client.WithInsecureSkipTLS()}

			if _, err := s.Head(context.Background(), ""); err == nil {
				t.Fatal("the fake server serves no repository")
			}

			mu.Lock()
			defer mu.Unlock()

			if got := slicesContains(seen, "git:s3cret"); got != tc.want {
				t.Errorf("token sent: %v, want %v (%v)", got, tc.want, seen)
			}
		})
	}
}

func slicesContains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}

	return false
}
