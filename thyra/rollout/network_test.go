package rollout

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/state"
)

// A machine tries another network first, and keeps it once it answers there. A network that
// Thyra doesn't reach it on is taken back, and the sync says so.
func TestNetworkChange(t *testing.T) {
	f := newFixture(t, nil)
	f.runner.Interval = 10 * time.Millisecond // a try takes 60 of these
	f.machines.live["192.0.2.11"] = nil
	f.machines.live["192.0.2.12"] = nil

	if _, _, err := f.sync(t); err != nil {
		t.Fatal(err)
	}

	// change syncs a change to node-2 alone.
	change := func(file, data string) (*state.Rollout, error) {
		f.repo.Commit("change", map[string]string{file: data})
		f.runner.Only, f.events = []string{"node-2"}, nil

		ro, _, err := f.sync(t)

		return ro, err
	}

	// link gives node-2 an address on its link. Its Machine has 192.0.2.12.
	link := func(address string) (*state.Rollout, error) {
		m := testdocs.Node2
		m.Patches = "- apiVersion: v1alpha1\n  kind: LinkConfig\n  name: lan\n  addresses:\n    - address: " + address + "/24\n"

		return change(testdocs.MachinesPath, testdocs.Machines(testdocs.Node1, m))
	}

	sysctl := "apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  net.ipv4.tcp_keepalive_time: \"601\"\n"
	if ro, err := change("machineconfig/common/zz-sysctl.yaml", sysctl); err != nil || !slices.Equal(f.events, []string{"gates", "apply 192.0.2.12", "gates"}) {
		t.Fatalf("not its network: %v, rollout %+v: %v", f.events, ro, err)
	}

	if ro, err := link("192.0.2.12"); err != nil || !slices.Equal(f.events, []string{"gates", "try 192.0.2.12", "apply 192.0.2.12", "gates"}) {
		t.Fatalf("its network: %v, rollout %+v: %v", f.events, ro, err)
	}

	config := string(f.machines.live["192.0.2.12"])

	ro, err := link("192.0.2.61")
	if err == nil || !strings.Contains(ro.Error, "node-2 didn't answer at 192.0.2.12 with its new network, so it went back to the old one. Nothing has changed") {
		t.Errorf("a mistake: rollout %+v: %v", ro, err)
	}

	if !slices.Equal(f.events, []string{"gates", "try 192.0.2.12"}) || string(f.machines.live["192.0.2.12"]) != config {
		t.Errorf("a mistake: %v, and node-2 runs with\n%s", f.events, f.machines.live["192.0.2.12"])
	}

	f.machines.stuck = true

	if ro, err := link("192.0.2.62"); err == nil || !strings.Contains(ro.Error, "it doesn't answer there either") {
		t.Errorf("one that stays away: rollout %+v: %v", ro, err)
	}
}
