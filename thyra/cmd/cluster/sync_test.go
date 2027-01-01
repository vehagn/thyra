package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
	"github.com/vehagn/thyra/thyra/workspace"
)

// TestSyncCommand runs thyra sync against a machine that doesn't answer: it is skipped as
// not yet enrolled, and the commit is recorded as applied. It takes the machines to sync by
// name, and one that git doesn't list is an error.
func TestSyncCommand(t *testing.T) {
	repo := gittest.New(t, "sha256")

	files := map[string]string{
		testdocs.ClusterPath: testdocs.Cluster("https://127.0.0.1:6443", "v1.14.7"),
		testdocs.MachinesPath: testdocs.Machines(testdocs.M{Name: "node-1", Role: "controlplane",
			UUID: "03000200-0400-0500-0006-000700080001", Address: "127.0.0.1"}),
	}

	common, err := filepath.Glob("../../scaffold/files/machineconfig/common/*.yaml")
	if err != nil || len(common) == 0 {
		t.Fatal("no files in common/", err)
	}

	for _, p := range common {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}

		files["machineconfig/common/"+filepath.Base(p)] = string(data)
	}

	head := repo.Commit("initial", files)

	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	w := testkit.NewWorkspaceIn(t, repo.Dir, bundle)

	if err := testkit.Run(CmdSync, "--output", "json", "node-1", "node-9"); err == nil || !strings.Contains(err.Error(), "no machine node-9") {
		t.Fatalf("err %v, want one about node-9", err)
	}

	if err := testkit.Run(CmdSync, "--output", "json", "node-1"); err != nil {
		t.Fatal(err)
	}

	st, err := state.Dir(w.File(workspace.StateDir)).Load()
	if err != nil {
		t.Fatal(err)
	}

	if st.Applied == nil || st.Applied.Commit != head || st.Rollout.Phase != state.PhaseDone || len(st.Machines) != 0 {
		t.Fatalf("state %+v %+v", st, st.Rollout)
	}
}

// What Ctrl-C leaves behind depends on whether we've asked the machine to restart.
func TestSyncInterrupted(t *testing.T) {
	for step, want := range map[string]string{
		state.StepPull:    "node-1 hasn't been changed",
		state.StepDrain:   "node-1 hasn't been changed",
		state.StepInstall: "node-1 hasn't restarted, so it still runs its old install",
		state.StepReboot:  "node-1 restarts by itself",
		state.StepSettle:  "node-1 has been changed",
	} {
		out := testkit.CaptureUI(t)

		if leftBehind(&state.Rollout{Node: "node-1", Step: step}, true); !strings.Contains(out.String(), want) {
			t.Errorf("%s: %q, want %q", step, out, want)
		}
	}
}

// tuppr would move the machines back to the version that it has.
func TestSyncBesideTuppr(t *testing.T) {
	t.Parallel()

	kinds := map[schema.GroupVersionResource]string{{Group: "tuppr.home-operations.com", Version: "v1alpha1", Resource: "talosupgrades"}: "TalosUpgradeList"}
	theirs := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "tuppr.home-operations.com/v1alpha1", "kind": "TalosUpgrade", "metadata": map[string]any{"name": "talos"},
	}}

	if err := checkTuppr(t.Context(), &gates.Checker{Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)}); err != nil {
		t.Errorf("without a TalosUpgrade: %v", err)
	}

	err := checkTuppr(t.Context(), &gates.Checker{Dynamic: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds, theirs)})
	if err == nil || !strings.Contains(err.Error(), "its TalosUpgrade (talos). Delete that first") {
		t.Errorf("with one: %v", err)
	}
}

// tuppr would only be in the way of a sync that upgrades too.
func TestSyncWhereTupprUpgrades(t *testing.T) {
	testkit.CaptureUI(t)

	root := t.TempDir()
	if err := testkit.Run(setup.CmdInit, root, "--yes", "--name", "home", "--secure-boot", "--thyra-url", "https://192.0.2.5:8443", "--flux-operator",
		"--repo-url", "https://git.example.com/home.git", "--build-in-cluster", "--tuppr", "--installer", "registry.example.com/talos"); err != nil {
		t.Fatal(err)
	}

	w, err := workspace.Open(root)
	if err != nil {
		t.Fatal(err)
	}

	up := &plan.Plan{Machines: []plan.Machine{{Name: "node-1", Action: plan.ActionUpgrade}}}
	if err := canSync(t.Context(), w, &Look{}, up); err == nil || !strings.Contains(err.Error(), "the cluster upgrades the OS by itself") {
		t.Errorf("thyra sync upgrades Talos too: %v", err)
	}
}
