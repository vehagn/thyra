package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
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

	common, _ := filepath.Glob("scaffold/files/machineconfig/common/*.yaml")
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

	w := workspaceIn(t, repo.Dir, bundle)

	if err := dispatch([]string{"sync", "--output", "json", "node-1", "node-9"}); err == nil || !strings.Contains(err.Error(), "no machine node-9") {
		t.Fatalf("err %v, want one about node-9", err)
	}

	if err := dispatch([]string{"sync", "--output", "json", "node-1"}); err != nil {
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
		out := captureUI(t)

		if leftBehind(&state.Rollout{Node: "node-1", Step: step}, true); !strings.Contains(out.String(), want) {
			t.Errorf("%s: %q, want %q", step, out, want)
		}
	}
}
