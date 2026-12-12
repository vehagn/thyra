package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
)

// TestRolloutEndpoint follows a repository through the server, as the e2e lab does.
func TestRolloutEndpoint(t *testing.T) {
	key, pub := gittest.NewKey(t)
	repo := gittest.New(t, formatcfg.SHA256)

	files := map[string]string{
		"talos/cluster.yaml":  "name: test\nendpoint: https://192.0.2.10:6443\n",
		"talos/machines.yaml": "machines:\n  - {name: node-1, role: controlplane, uuid: 03000200-0400-0500-0006-000700080001, address: 192.0.2.11}\n",
		"talos/versions.env":  "TALOS_VERSION=v1.14.7\nSCHEMATIC_ID=abc\n",
		"talos/rollout.yaml":  "gates: [{kind: nodes}]\n",
	}

	common, _ := filepath.Glob("../talos/common/*.yaml")
	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		files["talos/common/"+filepath.Base(p)] = string(data)
	}

	head := repo.Commit("initial", key, files)

	opts := &gitOptions{repo: repo.Dir, branch: "main", signers: gittest.SignersFile(t, "dev "+pub), stateDir: t.TempDir()}

	planner, err := opts.planner(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	w := &watcher{planner: planner, interval: time.Hour, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	t.Cleanup(func() { planner.Source.Close() })

	s := &Server{
		auth:             NewAuth("admin", "", time.Hour),
		adminTokenSHA256: HashToken(testAdminToken),
		log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		watch:            w,
	}

	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	get := func(path string) (int, []byte) {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer "+testAdminToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)

		return resp.StatusCode, body
	}

	if code, _ := get("/v1/rollout"); code != http.StatusServiceUnavailable {
		t.Errorf("before the first plan: %d", code)
	}

	w.refresh(context.Background())

	code, body := get("/v1/rollout")
	if code != http.StatusOK {
		t.Fatalf("rollout: %d %s", code, body)
	}

	var r state.Rollout
	if err := json.Unmarshal(body, &r); err != nil {
		t.Fatal(err)
	}

	if r.Commit != head || r.Phase != state.PhaseWaitingForSync || len(r.Gates) != 1 || r.Gates[0].OK {
		t.Errorf("rollout: %+v", r)
	}

	if code, body := get("/v1/plan"); code != http.StatusOK || !json.Valid(body) {
		t.Errorf("plan: %d %s", code, body)
	}

	// Without the token, nothing.
	resp, err := http.Get(srv.URL + "/v1/plan")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated plan: %d", resp.StatusCode)
	}
}

// TestSyncCommand runs thyra sync against a machine that doesn't answer: it is skipped as
// not yet enrolled, and the commit is recorded as applied.
func TestSyncCommand(t *testing.T) {
	key, pub := gittest.NewKey(t)
	repo := gittest.New(t, formatcfg.SHA256)

	files := map[string]string{
		"talos/cluster.yaml":  "name: test\nendpoint: https://127.0.0.1:6443\n",
		"talos/machines.yaml": "machines:\n  - {name: node-1, role: controlplane, uuid: 03000200-0400-0500-0006-000700080001, address: 127.0.0.1}\n",
		"talos/versions.env":  "TALOS_VERSION=v1.14.7\nSCHEMATIC_ID=abc\n",
	}

	common, _ := filepath.Glob("../talos/common/*.yaml")
	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		files["talos/common/"+filepath.Base(p)] = string(data)
	}

	head := repo.Commit("initial", key, files)

	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	data, err := yaml.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	secretsFile := filepath.Join(t.TempDir(), "secrets.yaml")
	if err := os.WriteFile(secretsFile, data, 0o600); err != nil {
		t.Fatal(err)
	}

	stateDir := t.TempDir()

	err = cmdSync([]string{"--secrets", secretsFile, "--repo", repo.Dir, "--branch", "main",
		"--allowed-signers", gittest.SignersFile(t, "dev "+pub), "--state-dir", stateDir, "--output", "json"})
	if err != nil {
		t.Fatal(err)
	}

	st, err := state.Dir(stateDir).Load()
	if err != nil {
		t.Fatal(err)
	}

	if st.Applied == nil || st.Applied.Commit != head || st.Rollout.Phase != state.PhaseDone || len(st.Machines) != 0 {
		t.Fatalf("state %+v %+v", st, st.Rollout)
	}
}

// Thyra's image has no /tmp: temporary files then go under the state folder.
func TestEnsureTemp(t *testing.T) {
	stateDir := t.TempDir()

	t.Setenv("TMPDIR", filepath.Join(stateDir, "missing"))

	if err := ensureTemp(stateDir); err != nil {
		t.Fatal(err)
	}

	dir, err := os.MkdirTemp("", "x-")
	if err != nil {
		t.Fatalf("no temporary folder after ensureTemp: %v", err)
	}

	if want := filepath.Join(stateDir, "tmp"); filepath.Dir(dir) != want {
		t.Errorf("temporary files in %s, want %s", filepath.Dir(dir), want)
	}

	// With a usable folder it changes nothing.
	t.Setenv("TMPDIR", stateDir)

	if err := ensureTemp(stateDir); err != nil || os.TempDir() != stateDir {
		t.Errorf("ensureTemp changed a usable TMPDIR: %s %v", os.TempDir(), err)
	}
}
