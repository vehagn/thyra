package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
)

func TestHandover(t *testing.T) {
	key, pub := gittest.NewKey(t)
	repo := gittest.New(t, formatcfg.SHA256)
	repo.Commit("initial", key, map[string]string{testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7")})

	// The cluster's Thyra, with an empty state folder.
	opts := &gitOptions{repo: repo.Dir, branch: "main", signers: gittest.SignersFile(t, "dev "+pub), stateDir: t.TempDir()}

	planner, err := opts.planner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { planner.Source.Close() })

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s := &Server{auth: NewAuth("admin", "", time.Hour), adminTokenSHA256: HashToken(testAdminToken), log: log,
		watch: &watcher{planner: planner, interval: time.Hour, log: log}}

	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	// The laptop's state folder, after a sync.
	laptop, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	applied := &state.Applied{Commit: "abc", At: time.Now().UTC()}
	if err := laptop.Save(&state.State{Applied: applied, Machines: map[string]state.Machine{"node-1": {Role: "controlplane", ConfigSHA256: "x"}},
		Rollout: &state.Rollout{Phase: state.PhaseDone}}); err != nil {
		t.Fatal(err)
	}

	if err := laptop.SaveRender("node-1", []byte("rendered")); err != nil {
		t.Fatal(err)
	}

	args := []string{"--url", srv.URL, "--token", testAdminToken, "--state-dir", string(laptop)}

	if err := cmdHandover(args); err != nil {
		t.Fatal(err)
	}

	got, err := planner.State.Load()
	if err != nil {
		t.Fatal(err)
	}

	if got.Applied == nil || got.Applied.Commit != "abc" || got.Machines["node-1"].ConfigSHA256 != "x" || got.Rollout != nil {
		t.Fatalf("taken over: %+v", got)
	}

	if r, _ := planner.State.Render("node-1"); string(r) != "rendered" {
		t.Fatalf("render %q", r)
	}

	if st, _ := laptop.Load(); st.HandedOver == nil || st.HandedOver.To != srv.URL {
		t.Fatalf("laptop not marked: %+v", st.HandedOver)
	}

	// Again: refused here, and there.
	if err := cmdHandover(args); err == nil {
		t.Fatal("handed over twice")
	}

	st, _ := laptop.Load()
	st.HandedOver = nil

	if err := laptop.Save(st); err != nil {
		t.Fatal(err)
	}

	if err := cmdHandover(args); err == nil {
		t.Fatal("the cluster's Thyra took a second state without --force")
	}
}

func TestAppliedIsPushed(t *testing.T) {
	root, remote := t.TempDir(), t.TempDir()

	for _, c := range [][]string{
		{"-C", remote, "init", "-q", "--bare", "-b", "main"},
		{"-C", root, "init", "-q", "-b", "main"},
		{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "one"},
		{"-C", root, "push", "-q", remote, "main"},
		{"-C", root, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "two"},
	} {
		if out, err := exec.Command("git", c...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", c, err, out)
		}
	}

	w, err := workspace.Create(root, v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{URL: remote, Branch: "main", Path: "talos"},
	}))
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("THYRA_WORKSPACE", w.Root)

	head := func(rev string) string {
		out, _ := exec.Command("git", "-C", root, "rev-parse", rev).Output()

		return strings.TrimSpace(string(out))
	}

	if err := appliedIsPushed(w.File(workspace.StateDir), head("HEAD~1")); err != nil {
		t.Errorf("pushed: %v", err)
	}

	if err := appliedIsPushed(w.File(workspace.StateDir), head("HEAD")); err == nil {
		t.Error("not pushed: want an error")
	}

	if err := appliedIsPushed(t.TempDir(), head("HEAD")); err != nil {
		t.Errorf("another state folder: %v", err)
	}
}
