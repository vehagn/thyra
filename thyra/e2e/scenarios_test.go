//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

// TestLab runs the scenarios in order; each needs the ones before it. `just lab e2e <name>`
// runs one of them against a lab where the earlier ones have run.
func TestLab(t *testing.T) {
	l := loadLab(t)

	for _, s := range []struct {
		name string
		fn   func(*testing.T, *lab)
	}{
		{"token", scenarioToken},
		{"enrol", scenarioEnrol},
		{"bootstrap", scenarioBootstrap},
		{"sync", scenarioSync},
		{"gates", scenarioGates},
		{"upgrade", scenarioUpgrade},
		{"serve", scenarioServe},
		{"reset", scenarioReset},
	} {
		if !t.Run(s.name, func(t *testing.T) { s.fn(t, l) }) {
			t.Fatalf("scenario %s failed; the ones after it need it", s.name)
		}
	}
}

// scenarioToken: Thyra hands an approved config only to a machine that presents its token,
// and serves it once. Uses a made-up machine, so the VMs are not involved.
func scenarioToken(t *testing.T, l *lab) {
	const uuid = "00000000-0000-4000-8000-00000000e2e0"

	cfg := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfg, []byte("version: v1alpha1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _, _ = tryRun(t, l.thyraBin, "forget", uuid) })

	t.Log("An unknown machine asks for its config: Thyra answers 503 and lists it as pending")

	if code := l.fetchConfig(t, uuid, "right"); code != http.StatusServiceUnavailable {
		t.Fatalf("unknown machine: got %d, want 503", code)
	}

	t.Log("Approve it for the token 'right', then ask with the wrong token: still 503")
	l.thyra(t, "approve", uuid, "--config", cfg, "--token-sha256", hash("right"), "--ttl", "5m")

	if code := l.fetchConfig(t, uuid, "wrong"); code != http.StatusServiceUnavailable {
		t.Fatalf("wrong token: got %d, want 503", code)
	}

	for _, m := range l.machines(t) {
		if m.UUID == uuid && m.TokenMismatches != 1 {
			t.Fatalf("Thyra counted %d token mismatches, want 1", m.TokenMismatches)
		}
	}

	t.Log("Ask with the right token: 200, and a second ask gets 503, since a config is served once")

	if code := l.fetchConfig(t, uuid, "right"); code != http.StatusOK {
		t.Fatalf("right token: got %d, want 200", code)
	}

	if code := l.fetchConfig(t, uuid, "right"); code != http.StatusServiceUnavailable {
		t.Fatalf("second fetch: got %d, want 503", code)
	}
}

// scenarioEnrol: the VMs boot their ISO and wait in Thyra as pending. The operator's steps
// follow: a Machine each, render, approve. Each VM then fetches its config,
// installs onto its OS disk and comes back with its name.
func scenarioEnrol(t *testing.T, l *lab) {
	want := hash(l.enrolToken)

	var pending []machine

	eventually(t, fmt.Sprintf("%d VMs to boot and ask Thyra for a config", l.nodes), 15*time.Minute, 10*time.Second, func() error {
		pending = pending[:0]

		for _, m := range l.machines(t) {
			if m.State == "pending" && strings.HasPrefix(m.RemoteAddr, "10.") {
				pending = append(pending, m)
			}
		}

		if len(pending) < l.nodes {
			return fmt.Errorf("%d of %d pending", len(pending), l.nodes)
		}

		return nil
	})

	sortByAddr(pending)

	for _, m := range pending {
		if m.TokenSHA256 != want {
			t.Fatalf("%s presented token %s, want the lab's %s", m.UUID, m.TokenSHA256, want)
		}
	}

	t.Log("Write a Machine per VM, as the operator would: one control plane each, by address")

	type entry struct {
		Name string `json:"name"`
		UUID string `json:"uuid"`
		Addr string `json:"addr"`
	}

	entries := make([]entry, 0, len(pending))
	for i, m := range pending {
		entries = append(entries, entry{nodeName(i), m.UUID, m.RemoteAddr})
		t.Logf("  %s  %s  %s", nodeName(i), m.UUID, m.RemoteAddr)

		data, err := v1alpha1.Marshal(v1alpha1.NewMachine(nodeName(i), v1alpha1.MachineSpec{
			Role: v1alpha1.RoleControlPlane, UUID: m.UUID, MAC: m.MAC, TokenSHA256: want, Address: m.RemoteAddr,
		}))
		if err != nil {
			t.Fatal(err)
		}

		path := filepath.Join(l.talosDir, "machines", nodeName(i)+".yaml")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Log("Render every machine's config, and a talosconfig for the first one")
	run(t, l.thyraBin, "render", "--dir", l.talosDir, "--secrets", l.secrets, "--out", l.configsDir(),
		"--talosconfig-endpoint", entries[0].Addr, "--all")

	for _, e := range entries {
		l.thyra(t, "approve", e.UUID, "--config", filepath.Join(l.configsDir(), e.Name+".yaml"),
			"--token-sha256", want, "--ttl", "1h")
	}

	nodes, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(l.dir, "nodes.json"), nodes, 0o600); err != nil {
		t.Fatal(err)
	}

	eventually(t, "every VM to fetch its config", 10*time.Minute, 10*time.Second, func() error {
		for _, m := range l.machines(t) {
			for _, e := range entries {
				if m.UUID == e.UUID && m.State != "enrolled" {
					return fmt.Errorf("%s is %s", e.Name, m.State)
				}
			}
		}

		return nil
	})

	for _, n := range l.enrolled(t) {
		eventually(t, n.name+" to install, reboot and answer with its config", 15*time.Minute, 10*time.Second, func() error {
			out, err := l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "hostname", "-o", "json")
			if err != nil {
				return err
			}

			rs, err := resources(out)
			if err != nil || len(rs) == 0 {
				return fmt.Errorf("no hostname yet: %v", err)
			}

			if got := spec(rs[0], "hostname"); got != n.name {
				return fmt.Errorf("hostname is %q", got)
			}

			// The hostname is set while Talos still runs from the ISO and installs; a
			// system disk exists only once it runs from the installed disk.
			out, err = l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "systemdisk", "-o", "json")
			if err != nil {
				return err
			}

			if rs, err = resources(out); err != nil || len(rs) == 0 {
				return fmt.Errorf("still running from the ISO: %v", err)
			}

			return nil
		})

		t.Logf("Did %s install onto its OS disk, leaving the boot medium and data disks alone?", n.name)
		checkSystemDisk(t, l, n)
	}
}

func checkSystemDisk(t *testing.T, l *lab, n labNode) {
	t.Helper()

	// A machine can still reboot right after the install shows (seen in CI: answered, then
	// refused): ask again for a while before calling it a failure.
	// Both reads in one go, since the reboot can come between them too (seen in CI:
	// disks answered, discoveredvolumes refused).
	var out, vols []byte

	eventually(t, n.name+" to answer from its installed disk", 5*time.Minute, 10*time.Second, func() error {
		var err error
		if out, err = l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "disks", "-o", "json"); err != nil {
			return err
		}

		vols, err = l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "discoveredvolumes", "-o", "json")

		return err
	})

	disks, err := resources(out)
	if err != nil {
		t.Fatal(err)
	}

	var osDisk string

	untouched := map[string]bool{} // the boot medium stand-in and the data disk

	for _, d := range disks {
		switch spec(d, "transport") {
		case "virtio":
			osDisk = spec(d, "dev_path")
		case "mmc", "nvme":
			untouched[spec(d, "dev_path")] = true
		}
	}

	if len(untouched) != 2 {
		t.Fatalf("%s should have an mmc and an NVMe disk, found %v", n.name, untouched)
	}

	volumes, err := resources(vols)
	if err != nil {
		t.Fatal(err)
	}

	for _, v := range volumes {
		if spec(v, "type") == "partition" && untouched[spec(v, "parent_dev_path")] {
			t.Fatalf("%s wrote partition %s onto %s", n.name, spec(v, "dev_path"), spec(v, "parent_dev_path"))
		}
	}

	out, err = l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "systemdisk", "-o", "json")
	if err != nil {
		t.Fatal(err)
	}

	sys, err := resources(out)
	if err != nil || len(sys) == 0 {
		t.Fatalf("%s has no system disk: %v", n.name, err)
	}

	if got := spec(sys[0], "devPath"); osDisk == "" || got != osDisk {
		t.Fatalf("%s installed onto %q, want the virtio OS disk %q", n.name, got, osDisk)
	}

	t.Logf("  %s runs from %s", n.name, osDisk)
}

// scenarioBootstrap: bootstrap etcd on the first node; every node becomes a healthy
// control plane and an etcd member. thyra etcd bootstrap does it, and refuses to do it twice.
func scenarioBootstrap(t *testing.T, l *lab) {
	nodes := l.enrolled(t)
	first := nodes[0].addr

	addrs := make([]string, 0, len(nodes))
	for _, n := range nodes {
		addrs = append(addrs, n.addr)
	}

	r := l.repo(t)
	args := []string{"etcd", "bootstrap", "--secrets", l.secrets, "--repo", r.dir, "--branch", "main",
		"--state-dir", filepath.Join(l.dir, "thyra-state")}

	t.Logf("thyra etcd bootstrap: etcd starts on the first control plane, %s", nodes[0].name)
	run(t, l.thyraBin, args...)

	t.Log("A second thyra etcd bootstrap finds etcd running and leaves it alone")

	out, err := exec.Command(l.thyraBin, args...).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "already bootstrapped") {
		t.Fatalf("second bootstrap said: %s", out)
	}

	t.Log("Wait for talosctl health: etcd, control planes, Kubernetes nodes Ready")

	if out, err := l.talosctl(t, "-n", first, "-e", first, "health", "--wait-timeout", "20m",
		"--control-plane-nodes", strings.Join(addrs, ","), "--worker-nodes", ""); err != nil {
		t.Fatalf("health: %v\n%s", err, out)
	}

	// Each node's EtcdMembers resource holds its own member ID, once it has joined.
	eventually(t, fmt.Sprintf("%d etcd members", len(nodes)), 5*time.Minute, 10*time.Second, func() error {
		ids := map[string]string{}

		for _, n := range nodes {
			out, err := l.talosctl(t, "-n", n.addr, "-e", first, "get", "etcdmembers", "-o", "json")
			if err != nil {
				return fmt.Errorf("%s: %w", n.name, err)
			}

			rs, err := resources(out)
			if err != nil {
				return err
			}

			if len(rs) == 0 || spec(rs[0], "memberID") == "" {
				return fmt.Errorf("%s is not an etcd member yet", n.name)
			}

			ids[spec(rs[0], "memberID")] = n.name
		}

		if len(ids) != len(nodes) {
			return fmt.Errorf("%d distinct members for %d nodes", len(ids), len(nodes))
		}

		return nil
	})
}
