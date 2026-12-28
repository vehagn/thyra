package rollout

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/state"
)

// inspect plans, and asks the machines.
func (f *fixture) inspect(t *testing.T) *plan.Plan {
	t.Helper()

	res, err := f.runner.Planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()

	configs, err := renderAll(res, f.bundle, nil)
	if err != nil {
		t.Fatal(err)
	}

	f.runner.Rerender = func(name, kube string) ([]byte, error) { return RenderMachine(res, f.bundle, nil, name, kube) }
	f.runner.Inspect(context.Background(), res, configs)

	return res.Plan
}

func synced(t *testing.T) *fixture {
	t.Helper()

	f := newFixture(t, nil)
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	return f
}

// The machines have the last word on what a sync does, not the record of the last one.
func TestInspect(t *testing.T) {
	f := synced(t)

	if p := f.inspect(t); p.Changes() || p.Phase != state.PhaseIdle || p.Machines[0].Live.Talos != "v1.14.7" {
		t.Fatalf("in sync: %+v", p)
	}

	// A record from before the machine was installed again, or none at all.
	st := f.stored(t)
	old := st.Machines["node-1"]
	old.SchematicID, old.ConfigSHA256 = strings.Repeat("0", 64), "old"
	st.Machines["node-1"] = old
	delete(st.Machines, "node-2")

	if err := f.runner.Planner.State.Save(st); err != nil {
		t.Fatal(err)
	}

	if a := actions(f.plan(t)); a["node-1"] != plan.ActionReinstall || a["node-2"] != plan.ActionInstall {
		t.Fatalf("by the record: %v", a)
	}

	if p := f.inspect(t); p.Changes() || p.Phase != state.PhaseIdle {
		t.Fatalf("asked: %v", p.Machines)
	}
}

func TestInspectDrift(t *testing.T) {
	f := synced(t)
	config := string(f.machines.live["192.0.2.11"])
	f.machines.live["192.0.2.11"] = []byte(config + "---\napiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  vm.swappiness: \"1\"\n")

	m := f.inspect(t).Machines[0]
	if m.Action != plan.ActionApply || !strings.Contains(m.Reasons[0], "outside git") || !strings.Contains(m.Diff, "-  vm.swappiness") && !strings.Contains(m.Diff, "-    vm.swappiness") {
		t.Fatalf("%s %q\n%s", m.Action, m.Reasons, m.Diff)
	}

	for _, secret := range []string{f.bundle.Cluster.Secret, f.bundle.Secrets.BootstrapToken, f.bundle.TrustdInfo.Token} {
		if strings.Contains(m.Diff, secret) {
			t.Fatal("the diff has a secret of the cluster")
		}
	}
}

// A machine that doesn't answer keeps what the record has for it.
func TestInspectSilent(t *testing.T) {
	f := synced(t)
	f.repo.Commit("sysctl", map[string]string{"machineconfig/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"})
	delete(f.machines.live, "192.0.2.12")

	p := f.inspect(t)
	if m := p.Machines[0]; m.Action != plan.ActionApply || !slices.Equal(m.Reasons, []string{"new config"}) || m.Live.Silent != "" {
		t.Errorf("node-1: %+v", m)
	}

	if m := p.Machines[1]; m.Action != plan.ActionApply || m.Live.Silent == "" || m.Live.Other {
		t.Errorf("node-2: %+v", m)
	}

	f.machines.uuids = map[string]string{"192.0.2.11": testdocs.Node2.UUID}

	if m := f.inspect(t).Machines[0]; !m.Live.Other {
		t.Errorf("node-1's address has another machine: %+v", m.Live)
	}
}

// Another installer, and extensions that a machine should have and doesn't, take an install.
func TestInspectReinstall(t *testing.T) {
	f := synced(t)
	f.repo.Commit("extension", map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7", "schematic: {customization: {systemExtensions: {officialExtensions: [siderolabs/i915]}}}"),
	})

	m := f.inspect(t).Machines[0]
	if m.Action != plan.ActionReinstall || m.Reasons[0] != "+siderolabs/i915" {
		t.Fatalf("%s %q", m.Action, m.Reasons)
	}

	if _, _, err := f.sync(t); err == nil || !strings.Contains(err.Error(), "came back without siderolabs/i915") {
		t.Fatalf("the fake doesn't have the extension: %v", err)
	}

	// Its config says the new installer by now, though it still runs without the extension.
	f.machines.live["192.0.2.11"], _ = f.config(t, "node-1")

	if m := f.inspect(t).Machines[0]; m.Action != plan.ActionReinstall || m.Reasons[0] != "it's running without siderolabs/i915" {
		t.Fatalf("%s %q", m.Action, m.Reasons)
	}
}

// Talos takes a config that encrypts partitions it has made already, or the other way around, and can't
// open them after a restart. A sync stops before that, and adds a new volume either way.
func TestEncryptionStays(t *testing.T) {
	const (
		luks = "encryption: {provider: luks2, keys: [{slot: 0, tpm: {}}]}\n"
		file = "machineconfig/common/encryption.yaml"
	)

	volume := func(kind, name, more string) string {
		return "apiVersion: v1alpha1\nkind: " + kind + "\nname: " + name + "\n" + more + "---\n"
	}
	talos := volume("VolumeConfig", "STATE", luks) + volume("VolumeConfig", "EPHEMERAL", luks)
	disk := "provisioning: {diskSelector: {match: system_disk}, minSize: 1GB}\n"

	f := synced(t)

	for _, step := range []struct{ name, docs, want string }{
		{"a volume that is new", volume("UserVolumeConfig", "data", disk+luks), ""},
		{"the volume without it", volume("UserVolumeConfig", "data", disk), "the encryption of data"},
		{"Talos's own partitions", volume("UserVolumeConfig", "data", disk+luks) + talos, "the encryption of EPHEMERAL and STATE"},
		{"back to what it was", volume("UserVolumeConfig", "data", disk+luks) + volume("RawVolumeConfig", "osd", disk), ""},
	} {
		f.repo.Commit(step.name, map[string]string{file: strings.TrimSuffix(step.docs, "---\n")})

		before := string(f.machines.live["192.0.2.11"])
		m := f.inspect(t).Machines[0]
		_, _, err := f.sync(t)

		if step.want == "" {
			if err != nil || m.Live.Problem != "" {
				t.Fatalf("%s: %q, %v", step.name, m.Live.Problem, err)
			}

			continue
		}

		if err == nil || !strings.Contains(err.Error(), step.want) || !strings.Contains(m.Live.Problem, step.want+", which Talos only does when it makes the partitions") ||
			!strings.Contains(m.Live.Problem, "thyra node replace node-1") {
			t.Errorf("%s: the plan says %q, and the sync %v", step.name, m.Live.Problem, err)
		}

		if string(f.machines.live["192.0.2.11"]) != before {
			t.Errorf("%s: node-1 got the config", step.name)
		}
	}
}

// The version that a machine runs decides if it's upgraded, and not the one on record.
func TestInspectUpgrade(t *testing.T) {
	cluster := func(talos string) map[string]string {
		return map[string]string{testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", talos) + "  kubernetesVersion: v1.35.2\n"}
	}

	f := newFixture(t, cluster("v1.14.7"))
	f.machines.live["192.0.2.11"], _ = f.config(t, "node-1")
	f.machines.live["192.0.2.12"], _ = f.config(t, "node-2")

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	f.machines.version["192.0.2.12"] = "v1.14.6" // e.g. after a rollback

	p := f.inspect(t)
	if m := p.Machines[0]; m.Action != plan.ActionNone {
		t.Errorf("node-1: %s %q", m.Action, m.Reasons)
	}

	if m := p.Machines[1]; m.Action != plan.ActionUpgrade || !slices.Equal(m.Reasons, []string{"Talos v1.14.6 → v1.14.7"}) {
		t.Errorf("node-2: %s %q %+v", m.Action, m.Reasons, m.Live)
	}

	f.repo.Commit("new version", cluster("v1.15.0"))
	f.machines.version["192.0.2.11"] = "v1.15.0"

	p = f.inspect(t)
	if m := p.Machines[0]; m.Action != plan.ActionApply || !slices.Equal(m.Reasons, []string{NewConfig}) {
		t.Errorf("node-1 was upgraded by hand: %s %q", m.Action, m.Reasons)
	}

	if m := p.Machines[1]; m.Action != plan.ActionUpgrade || !slices.Equal(m.Reasons, []string{"Talos v1.14.6 → v1.15.0", NewConfig}) {
		t.Errorf("node-2: %s %q %+v", m.Action, m.Reasons, m.Live)
	}

	// A config for the next version may have what this one doesn't know.
	f.machines.refuses = errors.New("unknown keys found during decoding")

	p = f.inspect(t)
	if m := p.Machines[0]; !strings.Contains(m.Live.Problem, "doesn't accept the config from git") {
		t.Errorf("node-1 has the version that the config is for: %+v", m.Live)
	}

	if m := p.Machines[1]; m.Action != plan.ActionUpgrade || m.Live.Problem != "" {
		t.Errorf("node-2: %s %+v", m.Action, m.Live)
	}

	f.machines.version["192.0.2.11"], f.machines.refuses = "v1.15.1", nil

	if m := f.inspect(t).Machines[0]; m.Action != plan.ActionUpgrade || len(m.Reasons) != 0 || !strings.Contains(m.Live.Problem, "we don't downgrade") {
		t.Errorf("a newer one: %s %q %+v", m.Action, m.Reasons, m.Live)
	}
}

func TestCheckUpgrade(t *testing.T) {
	for _, tc := range []struct{ from, to, kube, want string }{
		{"v1.14.7", "v1.14.8", "v1.35.2", ""},
		{"v1.14.7", "v1.15.0", "v1.35.2", ""},
		{"v1.15.0-rc.0", "v1.15.0", "v1.38.0-rc.0", ""},
		{"v1.15.0-heimdall.3", "v1.15.0-heimdall.4", "v1.38.0", ""},
		{"v1.15.0", "v1.14.8", "v1.35.2", "we don't downgrade"},
		{"v1.15.0", "v1.15.0-rc.0", "v1.35.2", "we don't downgrade"},
		{"v1.12.4", "v1.15.0", "v1.35.2", "too old to upgrade to Talos 1.15.0"},
		{"v1.15.0", "v1.99.0", "v1.35.2", "a newer version of Thyra"},
		{"v1.14.7", "v1.15.0", "v1.31.0", "1.31.0 is too old to be used with Talos 1.15.0"},
	} {
		err := checkUpgrade(tc.from, tc.to, tc.kube)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s to %s with Kubernetes %s: %v, want %q", tc.from, tc.to, tc.kube, err, tc.want)
		}
	}
}

func (f *fixture) config(t *testing.T, name string) ([]byte, error) {
	t.Helper()

	res, err := f.runner.Planner.Make(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()

	return RenderMachine(res, f.bundle, nil, name, "")
}

func (f *fixture) cordoned(t *testing.T, node string) bool {
	t.Helper()

	n, err := f.runner.Kube.CoreV1().Nodes().Get(context.Background(), node, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}

	return n.Spec.Unschedulable
}

// A drain that fails leaves no node cordoned, unless somebody had cordoned it before.
func TestDrainFails(t *testing.T) {
	f := synced(t)
	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}, pod("app", "node-1", "ReplicaSet"))
	kube.PrependReactor("create", "pods/eviction", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no")
	})

	f.runner.Kube = kube

	f.repo.Commit("our own installer", map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7", "installer: registry.example.com/talos/installer"),
	})

	if ro, _, err := f.sync(t); err == nil || ro.Step != state.StepDrain || ro.Drained != "" || f.cordoned(t, "node-1") {
		t.Fatalf("%+v: %v, cordoned %v", ro, err, f.cordoned(t, "node-1"))
	}

	if err := cordon(context.Background(), kube, "node-1", true); err != nil {
		t.Fatal(err)
	}

	if ro, _, err := f.sync(t); err == nil || ro.Drained != "" || !f.cordoned(t, "node-1") {
		t.Fatalf("somebody else's: %+v: %v, cordoned %v", ro, err, f.cordoned(t, "node-1"))
	}
}

// A pod that runs on a cordoned node as well, such as tuppr's, comes back there. It's moved once, and
// the machine doesn't wait for it to stay away.
func TestDrainComesBack(t *testing.T) {
	tuppr := func(n int) *corev1.Pod {
		p := pod(fmt.Sprint("tuppr-", n), "node-1", "ReplicaSet")
		p.UID = types.UID(p.Name)

		return p
	}

	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}}, tuppr(0))
	evicted := 0

	kube.PrependReactor("create", "pods/eviction", func(a k8stesting.Action) (bool, runtime.Object, error) {
		evicted++

		return true, nil, errors.Join(
			kube.Tracker().Delete(corev1.SchemeGroupVersion.WithResource("pods"), "default", a.(k8stesting.CreateAction).GetObject().(*policyv1.Eviction).Name),
			kube.Tracker().Add(tuppr(evicted)))
	})

	r := &Runner{Kube: kube, Interval: time.Millisecond}
	if ours, err := r.Drain(t.Context(), "node-1", time.Second); err != nil || !ours || evicted != 1 {
		t.Fatalf("%v, ours %v, evicted %d times", err, ours, evicted)
	}
}

// Only a pod that nothing recreates is gone for good after a drain.
func TestBare(t *testing.T) {
	owned, bare, daemon, done, elsewhere := pod("owned", "node-1", "ReplicaSet"), pod("bare", "node-1", ""), pod("daemon", "node-1", "DaemonSet"),
		pod("done", "node-1", ""), pod("elsewhere", "node-2", "")
	owned.OwnerReferences[0].Controller = ptr.To(true)
	done.Status.Phase = corev1.PodSucceeded

	for _, p := range []*corev1.Pod{bare, done, elsewhere} {
		p.OwnerReferences = nil
	}

	r := &Runner{Kube: fake.NewClientset(owned, bare, daemon, done, elsewhere)}
	if got, err := r.Bare(t.Context(), "node-1"); err != nil || !slices.Equal(got, []string{"default/bare"}) {
		t.Errorf("bare pods %q, %v", got, err)
	}
}

// An upgrade that ends before the machine restarts leaves the machine as it was, and its node takes
// pods again. After that, it's the next sync that sees to it.
func TestUpgradeCutShort(t *testing.T) {
	for name, tc := range map[string]struct {
		step      string
		interrupt bool
		at        string // where the sync says it was
		cordoned  bool
		restarts  bool
	}{
		"can't pull":                 {step: "pull", at: state.StepPull},
		"interrupted as it pulls":    {step: "pull", interrupt: true, at: state.StepPull},
		"can't install":              {step: "install", at: state.StepInstall},
		"interrupted as it installs": {step: "install", interrupt: true, at: state.StepInstall},
		"can't tell if it restarts":  {step: "restart", at: state.StepReboot, cordoned: true},
		"interrupted as it restarts": {step: "restart", interrupt: true, at: state.StepReboot, cordoned: true, restarts: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := synced(t)
			f.runner.Kube = fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}})

			f.repo.Commit("new version", map[string]string{
				testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.8", "installer: registry.example.com/talos/installer"),
			})

			res, err := f.runner.Planner.Make(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer res.Cleanup()

			configs, err := renderAll(res, f.bundle, nil)
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			f.machines.onStep = func(step string) error {
				if step != tc.step {
					return nil
				}

				if tc.interrupt {
					cancel()

					if step != "restart" { // Talos has the request by then
						return ctx.Err()
					}

					return nil
				}

				return errors.New("no")
			}

			ro, err := f.runner.Run(ctx, res, configs)
			if err == nil || errors.Is(err, context.Canceled) != tc.interrupt {
				t.Errorf("error %v", err)
			}

			if ro.Step != tc.at || f.cordoned(t, "node-1") != tc.cordoned || (ro.Drained != "") != tc.cordoned {
				t.Errorf("at %s, cordoned %v, drained %q", ro.Step, f.cordoned(t, "node-1"), ro.Drained)
			}

			if restarted := f.machines.boots["192.0.2.11"] > 0; restarted != tc.restarts {
				t.Errorf("restarted %v", restarted)
			}
		})
	}
}

// A run that ended while its machine installed leaves the node cordoned: the next one takes
// care of that, also when it has nothing else to do.
func TestDrainedBefore(t *testing.T) {
	f := synced(t)
	f.runner.Kube = fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Unschedulable: true}})

	st := f.stored(t)
	st.Rollout.Drained = "node-1"

	if err := f.runner.Planner.State.Save(st); err != nil {
		t.Fatal(err)
	}

	if ro, _, err := f.sync(t); err != nil || ro.Drained != "" || f.cordoned(t, "node-1") || f.stored(t).Rollout.Drained != "" {
		t.Fatalf("%+v: %v", ro, err)
	}
}

// Kubernetes only answers once the sync has got to that machine: still not somebody else's cordon.
func TestDrainedBeforeAndAgain(t *testing.T) {
	f := synced(t)
	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}, Spec: corev1.NodeSpec{Unschedulable: true}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}})

	away := true

	kube.PrependReactor("patch", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if away {
			away = false

			return true, nil, errors.New("connection refused")
		}

		return false, nil, nil
	})

	f.runner.Kube = kube

	st := f.stored(t)
	st.Rollout.Drained = "node-1"

	if err := f.runner.Planner.State.Save(st); err != nil {
		t.Fatal(err)
	}

	f.repo.Commit("our own installer", map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7", "installer: registry.example.com/talos/installer"),
	})

	if ro, _, err := f.sync(t); err != nil || ro.Drained != "" || f.cordoned(t, "node-1") {
		t.Fatalf("%+v: %v, cordoned %v", ro, err, f.cordoned(t, "node-1"))
	}
}

// There's room for one drained node on record, so the next machine waits until that one is back.
func TestDrainedAnother(t *testing.T) {
	f := synced(t)
	kube := fake.NewClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-1"}},
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-2"}, Spec: corev1.NodeSpec{Unschedulable: true}})

	kube.PrependReactor("patch", "nodes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return a.(k8stesting.PatchAction).GetName() == "node-2", nil, errors.New("denied by a webhook")
	})

	f.runner.Kube = kube

	st := f.stored(t)
	st.Rollout.Drained = "node-2"

	if err := f.runner.Planner.State.Save(st); err != nil {
		t.Fatal(err)
	}

	f.repo.Commit("our own installer", map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7", "installer: registry.example.com/talos/installer"),
	})

	ro, _, err := f.sync(t)
	if err == nil || !strings.Contains(err.Error(), "node-2 is still cordoned") || f.stored(t).Rollout.Drained != "node-2" || f.cordoned(t, "node-1") {
		t.Fatalf("%+v: %v, cordoned %v", ro, err, f.cordoned(t, "node-1"))
	}
}

// What a sync logs may end up in a CI job's public log.
func TestLogHasNoSecrets(t *testing.T) {
	f := synced(t)
	f.repo.Commit("another name for the machines", map[string]string{
		"machineconfig/controlplane/zz.yaml": "machine:\n  certSANs: [talos.example.com]\n",
	})

	var log strings.Builder

	f.runner.Log = slog.New(slog.NewTextHandler(&log, nil))

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(log.String(), "talos.example.com") {
		t.Fatalf("no diff:\n%s", log.String())
	}

	for _, secret := range []string{f.bundle.TrustdInfo.Token, f.bundle.Cluster.Secret, base64.StdEncoding.EncodeToString(f.bundle.Certs.OS.Key)} {
		if strings.Contains(log.String(), secret) {
			t.Errorf("it has a secret:\n%s", log.String())
		}
	}
}

func TestSkipGates(t *testing.T) {
	f := synced(t)
	f.repo.Commit("sysctl", map[string]string{
		"machineconfig/common/zz-sysctl.yaml": "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n",
		testdocs.RolloutPath:                  testdocs.Rollout("readyFor: 20ms\ngateTimeout: 1ms"),
	})

	f.gates.ok = func() bool { return false }

	if _, _, err := f.sync(t); err == nil || !strings.Contains(err.Error(), "the cluster isn't healthy before the change") {
		t.Fatal(err)
	}

	var steps []string

	f.runner.SkipGates = []string{"etcd", "nodes", "tuppr"}
	f.runner.Watch = func(ro state.Rollout) { steps = append(steps, strings.TrimSpace(ro.Node+" "+ro.Step)) }

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	if want := []string{"", "node-1 gate_before", "node-1 apply", "node-1 settle", "node-1 gate_after", "", "node-2 gate_before"}; !slices.Equal(steps[:len(want)], want) {
		t.Fatalf("steps %q", steps)
	}
}
