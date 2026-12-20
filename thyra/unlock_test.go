package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/state"
)

const (
	uuid1 = "03000200-0400-0500-0006-000700080001"
	uuid2 = "03000200-0400-0500-0006-000700080002"
)

// fakeCluster: node-1 is installed with an old config; node-2 doesn't answer.
type fakeCluster struct{ live map[string][]byte }

func (f *fakeCluster) Node(_ context.Context, addr string) (rollout.Node, error) {
	return &fakeNode{f, addr}, nil
}

type fakeNode struct {
	f    *fakeCluster
	addr string
}

func (n *fakeNode) Version(context.Context) (string, error) {
	if _, ok := n.f.live[n.addr]; !ok {
		return "", rollout.ErrNotReachable
	}

	return "v1.14.7", nil
}

func (n *fakeNode) DryRun(_ context.Context, cfg []byte) (string, bool, error) {
	return "", !bytes.Equal(n.f.live[n.addr], cfg), nil
}

func (n *fakeNode) KubernetesVersion(context.Context) (string, error) {
	cfg, err := configloader.NewFromBytes(n.f.live[n.addr])
	if err != nil {
		return render.DefaultKubernetesVersion(), nil //nolint:nilerr // a stand-in, not a config
	}

	return render.KubernetesVersion(cfg)
}

func (n *fakeNode) Apply(_ context.Context, cfg []byte) error {
	n.f.live[n.addr] = cfg

	return nil
}

func (n *fakeNode) BootID(context.Context) (string, error) { return "boot", nil }

func (n *fakeNode) Upgrade(context.Context, string, bool) error {
	return errors.New("no upgrades here")
}

func (n *fakeNode) Ready(context.Context) (string, error) { return "", nil }

func (n *fakeNode) EtcdMembers(context.Context) ([]string, error) { return nil, errors.New("no etcd") }

func (n *fakeNode) Bootstrap(context.Context) error { return errors.New("no bootstrap here") }

func (n *fakeNode) Close() error { return nil }

type passGates struct{}

func (passGates) Check(_ context.Context, gs []gates.Gate) []state.GateResult {
	out := []state.GateResult{}
	for _, g := range gs {
		out = append(out, state.GateResult{Name: g.Name, Kind: g.Type, OK: true})
	}

	return out
}

// TestUnlock lends the bundle to a running Thyra: node-1, installed, is adopted and synced;
// node-2, listed with a token hash, gets its config approved from git and can fetch it
// once. Locking takes back what wasn't fetched.
func TestUnlock(t *testing.T) {
	key, pub := gittest.NewKey(t)
	repo := gittest.New(t, formatcfg.SHA256)

	token := "node-2-token"
	files := map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7"),
		testdocs.MachinesPath: testdocs.Machines(
			testdocs.M{Name: "node-1", Role: "controlplane", UUID: uuid1, Address: "192.0.2.11"},
			testdocs.M{Name: "node-2", Role: "worker", UUID: uuid2, Address: "192.0.2.12", TokenSHA256: HashToken(token)}),
	}

	common, _ := filepath.Glob("scaffold/files/talos/common/*.yaml")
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
	t.Cleanup(func() { planner.Source.Close() })

	cluster := &fakeCluster{live: map[string][]byte{"192.0.2.11": []byte("old")}}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := NewStore(16)
	v := newVault()

	w := &watcher{planner: planner, interval: time.Hour, log: log, vault: v, store: store,
		targets: func(context.Context, *secrets.Bundle, *render.Inventory) (*rollout.Runner, func(), error) {
			return &rollout.Runner{Machines: cluster, Gates: passGates{}}, func() {}, nil
		}}

	s := &Server{store: store, auth: NewAuth("admin", "", time.Hour), adminTokenSHA256: HashToken(testAdminToken),
		defaultTTL: 2 * time.Hour, maxTTL: 6 * time.Hour, log: log, watch: w, vault: v}

	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	call := func(method, path string, body []byte) (int, []byte) {
		req, _ := http.NewRequest(method, srv.URL+path, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testAdminToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		out, _ := io.ReadAll(resp.Body)

		return resp.StatusCode, out
	}

	fetch := func(uuid, token string) int {
		resp, err := http.Get(srv.URL + "/v1/config?uuid=" + uuid + "&token=" + token)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		return resp.StatusCode
	}

	// Locked: a plan, nothing else.
	w.refresh(context.Background())

	if _, ok := store.Get(uuid2); ok || len(cluster.live) != 1 || string(cluster.live["192.0.2.11"]) != "old" {
		t.Fatal("acted while locked")
	}

	if code, body := call(http.MethodPut, "/v1/unlock", []byte("not: a bundle")); code != http.StatusBadRequest {
		t.Fatalf("bad bundle: %d %s", code, body)
	}

	if code, _ := call(http.MethodPut, "/v1/unlock?ttl=7h", bundleYAML(t)); code != http.StatusBadRequest {
		t.Fatalf("ttl over the maximum: %d", code)
	}

	code, body := call(http.MethodPut, "/v1/unlock?ttl=1h", bundleYAML(t))
	if code != http.StatusOK {
		t.Fatalf("unlock: %d %s", code, body)
	}

	var u Unlock
	if err := json.Unmarshal(body, &u); err != nil || !u.Unlocked {
		t.Fatalf("unlock: %s %v", body, err)
	}

	w.refresh(context.Background())

	// node-1 is adopted and gets its config; node-2 doesn't answer, so it is approved for
	// enrolment instead.
	if string(cluster.live["192.0.2.11"]) == "old" {
		t.Fatal("node-1 not synced")
	}

	st, err := planner.State.Load()
	if err != nil {
		t.Fatal(err)
	}

	if st.Applied == nil || st.Applied.Commit != head || st.Rollout.Phase != state.PhaseDone {
		t.Fatalf("state after sync: %+v", st)
	}

	if m, ok := store.Get(uuid2); !ok || m.State != StateApproved {
		t.Fatalf("node-2 not approved from git: %+v", m)
	}

	if code := fetch(uuid2, "wrong"); code != http.StatusServiceUnavailable {
		t.Fatalf("wrong token: %d", code)
	}

	if code := fetch(uuid2, token); code != http.StatusOK {
		t.Fatalf("fetch: %d", code)
	}

	// node-2 has its config now, but is still installing: a sync skips it, and must not
	// ask for the next one right away.
	res, err := planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if again := w.act(context.Background(), res); again {
		t.Fatal("a sync that only skipped a machine asked for another at once")
	}

	res.Cleanup()

	// Asked again after enrolling: not approved again by itself.
	fetch(uuid2, token)
	w.refresh(context.Background())

	if m, _ := store.Get(uuid2); m.State != StatePending || !m.Reenrol {
		t.Fatalf("re-enrol was approved: %+v", m)
	}

	// A new lend approves nothing that asked twice, and locking revokes waiting configs.
	store.Forget(uuid2)
	w.refresh(context.Background())

	if m, _ := store.Get(uuid2); m.State != StateApproved {
		t.Fatalf("not approved after forget: %+v", m)
	}

	if code, _ := call(http.MethodDelete, "/v1/unlock", nil); code != http.StatusOK {
		t.Fatal("lock failed")
	}

	if m, _ := store.Get(uuid2); m.State != StatePending {
		t.Fatalf("lock left an approval: %+v", m)
	}

	if _, _, _, ok := v.get(); ok {
		t.Fatal("still unlocked")
	}
}

func TestVaultExpires(t *testing.T) {
	v := newVault()
	now := time.Now()
	v.now = func() time.Time { return now }

	v.lend(&secrets.Bundle{}, nil, time.Hour)

	if _, _, _, ok := v.get(); !ok {
		t.Fatal("not lent")
	}

	now = now.Add(time.Hour)

	if _, _, _, ok := v.get(); ok {
		t.Fatal("kept past its deadline")
	}
}

func bundleYAML(t *testing.T) []byte {
	t.Helper()

	b, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	data, err := yaml.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := parseBundle(data); err != nil {
		t.Fatal(errors.Join(errors.New("round trip"), err))
	}

	return data
}

// A lend carries registry logins after the bundle; anything else after it is refused.
func TestParseLend(t *testing.T) {
	auth := "apiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: me\npassword: s3cret\n"

	b, docs, err := parseLend(append(bundleYAML(t), []byte("\n---\n"+auth)...))
	if err != nil || b == nil || len(docs) != 1 || !strings.Contains(string(docs[0].Data), "s3cret") {
		t.Fatalf("bundle %v, docs %v, err %v", b != nil, docs, err)
	}

	if _, _, err := parseLend(append(bundleYAML(t), []byte("\n---\napiVersion: v1alpha1\nkind: SysctlConfig\nparams: {a: b}\n")...)); err == nil {
		t.Error("a SysctlConfig was lent with the bundle")
	}

	dir := t.TempDir()
	bundleFile, authFile := filepath.Join(dir, "bundle.yaml"), filepath.Join(dir, "auth.yaml")
	os.WriteFile(bundleFile, bundleYAML(t), 0o600)
	os.WriteFile(authFile, []byte(auth), 0o600)

	body, err := lendBody(bundleFile, authFile)
	if err != nil {
		t.Fatal(err)
	}

	if _, docs, err := parseLend(body); err != nil || len(docs) != 1 {
		t.Fatalf("lendBody: docs %v, err %v", docs, err)
	}

	if body, err := lendBody(bundleFile, filepath.Join(dir, "none.yaml")); err != nil || len(body) == 0 {
		t.Fatalf("a missing auth file should lend the bundle alone: %v", err)
	}
}
