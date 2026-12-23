package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

func (n *fakeNode) UUID(context.Context) (string, error) { return "", nil }

func (n *fakeNode) DryRun(_ context.Context, cfg []byte) (bool, error) {
	return !bytes.Equal(n.f.live[n.addr], cfg), nil
}

func (n *fakeNode) KubernetesVersion(context.Context) (string, error) {
	cfg, err := configloader.NewFromBytes(n.f.live[n.addr])
	if err != nil {
		return render.DefaultKubernetesVersion(), nil //nolint:nilerr // a stand-in, not a config
	}

	return render.KubernetesVersion(cfg)
}

func (n *fakeNode) Config(context.Context) ([]byte, error) { return n.f.live[n.addr], nil }

func (n *fakeNode) Compare(context.Context, []byte) (render.Change, error) {
	return render.Change{}, nil
}

func (n *fakeNode) Try(context.Context, []byte, time.Duration) error {
	return errors.New("no tries here")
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

func (n *fakeNode) Extensions(context.Context) ([]string, error) { return nil, nil }

func (n *fakeNode) EtcdMembers(context.Context) ([]string, error) { return nil, errors.New("no etcd") }

func (n *fakeNode) Bootstrap(context.Context) error { return errors.New("no bootstrap here") }

func (n *fakeNode) Restore(context.Context, io.Reader) error { return errors.New("no restore here") }

func (n *fakeNode) Close() error { return nil }

type passGates struct{}

func (passGates) Check(_ context.Context, gs []gates.Gate) []state.GateResult {
	out := []state.GateResult{}
	for _, g := range gs {
		out = append(out, state.GateResult{Name: g.Name, Kind: g.Type, OK: true})
	}

	return out
}

// testWatcher is a watcher on repo's main, whose syncs reach cluster behind gates.
func testWatcher(t *testing.T, repo *gittest.Repo, cluster *fakeCluster, gates rollout.Gates) *watcher {
	t.Helper()

	opts := &gitOptions{repo: repo.Dir, branch: "main", stateDir: t.TempDir(), reach: func(*render.Inventory) *rollout.Runner {
		return &rollout.Runner{Machines: cluster, Gates: gates, Interval: 10 * time.Millisecond}
	}}

	planner, err := opts.planner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { planner.Source.Close() })

	return &watcher{planner: planner, interval: time.Hour, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		opts: opts, secrets: newHeldSecrets(), store: NewStore(16)}
}

// clusterFiles are cluster.yaml, the scaffold's common documents and machines, and a rollout
// that doesn't wait for a changed machine to stay ready.
func clusterFiles(t *testing.T, machines ...testdocs.M) map[string]string {
	t.Helper()

	files := map[string]string{
		testdocs.ClusterPath:  testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7"),
		testdocs.MachinesPath: testdocs.Machines(machines...),
		testdocs.RolloutPath:  testdocs.Rollout("readyFor: 0s"),
	}

	common, _ := filepath.Glob("scaffold/files/machineconfig/common/*.yaml")
	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		files["machineconfig/common/"+filepath.Base(p)] = string(data)
	}

	return files
}

// refresh plans once, and waits for the sync that starts, if one does.
func refresh(w *watcher) {
	w.refresh(context.Background())
	w.wait()
}

// poked reports whether the watcher asked for another plan, and takes the poke.
func poked(w *watcher) bool {
	select {
	case <-w.pokes():
		return true
	default:
		return false
	}
}

// TestServeWithSecrets: thyra serve holding the bundle adopts and syncs node-1, which is
// installed; node-2, listed with a token hash, gets its config approved from git and can
// fetch it once.
func TestServeWithSecrets(t *testing.T) {
	repo := gittest.New(t, formatcfg.SHA256)

	token := "node-2-token"
	head := repo.Commit("initial", clusterFiles(t,
		testdocs.M{Name: "node-1", Role: "controlplane", UUID: uuid1, Address: "192.0.2.11"},
		testdocs.M{Name: "node-2", Role: "worker", UUID: uuid2, Address: "192.0.2.12", TokenSHA256: HashToken(token)}))

	cluster := &fakeCluster{live: map[string][]byte{"192.0.2.11": []byte("old")}}
	w := testWatcher(t, repo, cluster, passGates{})
	planner, store, held, log := w.planner, w.store, w.secrets, w.log

	s := &Server{store: store, adminTokenSHA256: HashToken(testAdminToken),
		log: log}

	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	fetch := func(uuid, token string) int {
		resp, err := http.Get(srv.URL + "/v1/config?uuid=" + uuid + "&token=" + token)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		return resp.StatusCode
	}

	// Without the secrets: a plan, nothing else.
	refresh(w)

	if _, ok := store.Get(uuid2); ok || len(cluster.live) != 1 || string(cluster.live["192.0.2.11"]) != "old" {
		t.Fatal("acted without the secrets")
	}

	bundle, err := parseBundle(bundleYAML(t))
	if err != nil {
		t.Fatal(err)
	}

	held.hold(bundle, nil, time.Hour)

	refresh(w)

	// node-1 is adopted and gets its config; node-2 doesn't answer, so it is approved for
	// enrolment instead.
	if string(cluster.live["192.0.2.11"]) == "old" {
		t.Fatal("node-1 not synced")
	}

	if !poked(w) {
		t.Fatal("a sync that changed a machine didn't ask for a new plan")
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
	refresh(w)

	if poked(w) {
		t.Fatal("a sync that only skipped a machine asked for another at once")
	}

	// Asked again after enrolling: not approved again by itself.
	fetch(uuid2, token)
	refresh(w)

	if m, _ := store.Get(uuid2); m.State != StatePending || !m.Reenrol {
		t.Fatalf("re-enrol was approved: %+v", m)
	}

	// Thyra started again doesn't know it, and hands it its config.
	w.store = NewStore(16)
	refresh(w)

	if m, _ := w.store.Get(uuid2); m.State != StateApproved {
		t.Fatalf("not approved after a restart: %+v", m)
	}
}

// blockedGates fail until opened.
type blockedGates struct{ open atomic.Bool }

func (b *blockedGates) Check(_ context.Context, gs []gates.Gate) []state.GateResult {
	out := passGates{}.Check(context.Background(), gs)
	for i := range out {
		out[i].OK = b.open.Load()
	}

	return out
}

// TestEnrolWhileSyncing: a sync of node-1 waits on its gates, which can take half an hour. A
// machine committed meanwhile gets its config all the same, and its commit is synced as soon
// as the first one is.
func TestEnrolWhileSyncing(t *testing.T) {
	repo := gittest.New(t, formatcfg.SHA256)
	node1 := testdocs.M{Name: "node-1", Role: "controlplane", UUID: uuid1, Address: "192.0.2.11"}
	node2 := testdocs.M{Name: "node-2", Role: "worker", UUID: uuid2, Address: "192.0.2.12", TokenSHA256: HashToken("token")}

	repo.Commit("one machine", clusterFiles(t, node1))

	cluster := &fakeCluster{live: map[string][]byte{"192.0.2.11": []byte("old")}}
	gates := &blockedGates{}
	w := testWatcher(t, repo, cluster, gates)

	bundle, err := parseBundle(bundleYAML(t))
	if err != nil {
		t.Fatal(err)
	}

	w.secrets.hold(bundle, nil, time.Hour)
	w.refresh(context.Background())

	head := repo.Commit("another", map[string]string{testdocs.MachinesPath: testdocs.Machines(node1, node2)})
	w.refresh(context.Background())

	st, err := w.planner.State.Load()
	if err != nil || st.Applied != nil {
		t.Fatalf("the first sync is over, so this tests nothing: %+v, %v", st.Applied, err)
	}

	cfg, outcome := w.store.Fetch(Request{UUID: uuid2, Token: "token"})
	if outcome != OutcomeServed || !bytes.Contains(cfg, []byte("hostname: node-2")) {
		t.Fatalf("node-2 asked during the sync: %s\n%s", outcome, cfg)
	}

	gates.open.Store(true)
	w.wait()

	if !poked(w) {
		t.Fatal("nothing asked for the commit that waited")
	}

	refresh(w)

	if st, err = w.planner.State.Load(); err != nil || st.Applied == nil || st.Applied.Commit != head {
		t.Fatalf("applied %+v, want %s (%v)", st.Applied, head, err)
	}
}

// TestSyncStopsWithServe: when serve ends, a sync that waits on its gates stops, and says so
// in the state folder before the watcher is gone.
func TestSyncStopsWithServe(t *testing.T) {
	repo := gittest.New(t, formatcfg.SHA256)
	repo.Commit("one machine", clusterFiles(t, testdocs.M{Name: "node-1", Role: "controlplane", UUID: uuid1, Address: "192.0.2.11"}))

	w := testWatcher(t, repo, &fakeCluster{live: map[string][]byte{"192.0.2.11": []byte("old")}}, &blockedGates{})

	bundle, err := parseBundle(bundleYAML(t))
	if err != nil {
		t.Fatal(err)
	}

	w.secrets.hold(bundle, nil, time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)
		w.run(ctx)
	}()

	phase := func() string {
		st, err := w.planner.State.Load()
		if err != nil {
			t.Fatal(err)
		}

		if st.Rollout == nil {
			return ""
		}

		return st.Rollout.Phase
	}

	for deadline := time.Now().Add(time.Minute); phase() != state.PhaseBlocked; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no blocked sync: %q", phase())
		}
	}

	cancel()
	<-done

	if got := phase(); got != state.PhaseFailed {
		t.Errorf("after serve ended the sync is %q", got)
	}
}

func TestHeldSecretsExpire(t *testing.T) {
	h := newHeldSecrets()
	now := time.Now()
	h.now = func() time.Time { return now }

	h.hold(&secrets.Bundle{}, nil, time.Hour)

	if _, _, _, ok := h.get(); !ok {
		t.Fatal("not held")
	}

	now = now.Add(time.Hour)

	if _, _, _, ok := h.get(); ok {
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

// serve holds registry logins with the bundle; any other document beside them is refused.
func TestLoadServeSecrets(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no logins of the user's own

	auth := "apiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: me\npassword: s3cret\n"
	dir := t.TempDir()
	write := func(name, data string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}

		return p
	}

	bundleFile := write("bundle.yaml", string(bundleYAML(t)))

	b, docs, err := loadServeSecrets(bundleFile, write("auth.yaml", auth))
	if err != nil || b == nil || len(docs) != 1 || !strings.Contains(string(docs[0].Data), "s3cret") {
		t.Fatalf("bundle %v, docs %v, err %v", b != nil, docs, err)
	}

	if b, docs, err := loadServeSecrets(bundleFile, filepath.Join(dir, "none.yaml")); err != nil || b == nil || len(docs) != 0 {
		t.Fatalf("a missing auth file should hold the bundle alone: docs %v, err %v", docs, err)
	}

	if _, _, err := loadServeSecrets(write("not-a-bundle.yaml", "not: a bundle\n"), ""); err == nil {
		t.Error("took something that isn't a bundle")
	}

	if _, _, err := loadServeSecrets(bundleFile, write("sysctl.yaml", "apiVersion: v1alpha1\nkind: SysctlConfig\nparams: {a: b}\n")); err == nil {
		t.Error("a SysctlConfig was held with the bundle")
	}
}
