package bootstrap

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/workspace"
)

// startsFromMedium has an installed machine start from its boot medium, until it's told what to do. It
// returns what that was. Once we wait for it, it first does what's in meanwhile.
func (l *lab) startsFromMedium(m *bootedMachine, serial string, meanwhile ...func()) <-chan string {
	installed := m.config

	l.mu.Lock()
	m.config = nil // Talos doesn't answer there
	m.off = true
	l.mu.Unlock()

	l.starts++
	start := strconv.Itoa(l.starts)
	told := make(chan string, 1)

	go func() {
		waited := false

		for range 300 {
			l.mu.Lock()
			token := m.token
			l.mu.Unlock()

			a := l.store.AskBoot(protocol.Request{
				UUID: m.uuid, Token: token, Start: start, Disks: []protocol.Disk{{Name: "nvme1n1", Model: "KINGSTON", Serial: serial, Bytes: 240e9}},
			}, m.dhcp)
			if a.Do == protocol.Wait && !waited {
				waited = true

				for _, do := range meanwhile {
					do()
				}
			}

			// Told to start its disk before we wait for it, a machine would: here it asks again.
			if a.Do == protocol.Wait || a.Do == protocol.Start && !waited {
				time.Sleep(100 * time.Millisecond)

				continue
			}

			l.mu.Lock()
			m.off = false

			if a.Do == protocol.Wipe {
				for _, d := range a.Disks {
					m.fill(d)
				}

				m.wiped, m.name = nil, ""
				l.restart(m)
			} else {
				m.config = installed
			}

			l.mu.Unlock()

			told <- a.Do

			return
		}

		told <- "nothing"
	}()

	return told
}

// A machine that started from its boot medium is installed again from there: a control plane node, which can't leave
// etcd by itself.
func TestNodeReplaceFromMedium(t *testing.T) {
	l := newCluster(t, true, 3, 3)
	all := []string{"node-1", "node-2", "node-3"}
	node3, token := l.machines[2], l.machines[2].token
	serial := "50026B7687000001"
	node3.disk("nvme1n1").Serial = serial

	const (
		itself = ""
		no     = "n"
		yes    = "y"
	)

	out := testkit.CaptureUI(t)
	told := l.startsFromMedium(node3, serial)

	if err := l.replace("node-3", itself, no); err == nil || !strings.Contains(err.Error(), "node-3 is left as it is, and starts from its disk") {
		t.Fatalf("without a yes: %v", err)
	}

	if do := <-told; do != protocol.Start {
		t.Errorf("without a yes it's told %q", do)
	}

	l.wantNodes(all, all)
	l.wantInstalled()

	told = l.startsFromMedium(node3, serial)

	if err := l.replace("node-3", itself, yes, noExtension); err != nil {
		t.Fatal(err)
	}

	if do := <-told; do != protocol.Wipe {
		t.Errorf("it's told %q", do)
	}

	l.wantInstalled()
	l.wantNodes(all, all)
	l.wantPlan(map[string]string{"node-1": plan.ActionNone, "node-2": plan.ActionNone, "node-3": plan.ActionNone})

	if node3.token != token || l.machineDoc("node-3").TokenSHA256 != enrol.HashToken(token) {
		t.Error("it has a new token, but the ISO on its boot medium has the old one")
	}

	if n := slices.Compact(slices.Clone(l.etcd)); len(l.etcd) != 3 || len(n) != 3 {
		t.Errorf("etcd has %v", l.etcd)
	}

	for _, s := range []string{
		"node-3 doesn't answer at 192.0.2.13",
		"node-3 has started from its boot medium, and Talos is already installed on nvme1n1 (KINGSTON, 240 GB, serial " + serial + ")",
	} {
		if !strings.Contains(out.String(), s) {
			t.Errorf("it doesn't say %q:\n%s", s, out)
		}
	}
}

// A new machine that boots from the shared ISO has no name yet, but may have an old install as well. The
// cluster's own machines, which may have the same ISO, are left alone.
func TestNodeAddOldInstall(t *testing.T) {
	l := newCluster(t, false, 1, 1)
	out := testkit.CaptureUI(t)

	m := l.machine(workspace.SharedToken, "4c4c4544-0042-3510-8052-b4c04f4d9999", "192.0.2.150")
	m.disk("nvme1n1").Serial = "50026B7687000002"
	l.machines = append(l.machines, m)

	member := make(chan string, 1)
	told := l.startsFromMedium(m, "50026B7687000002", func() {
		member <- l.store.AskBoot(protocol.Request{UUID: l.machines[0].uuid, Token: m.token, Start: "x"}, l.machines[0].dhcp).Do
	})

	err := l.node("add", []string{anyWorker, "y", likeTheOthers, noExtension, commitMachines}, func(ctx context.Context, b *bootstrapper) error {
		b.o.SharedISO = true

		return b.add(ctx, []string{"node-2"})
	})
	if err != nil {
		t.Fatal(err)
	}

	if do := <-told; do != protocol.Wipe {
		t.Errorf("the new machine is told %q", do)
	}

	if do := <-member; do != protocol.Start {
		t.Errorf("node-1 is told %q", do)
	}

	if s := "The machine at 192.0.2.150 has started from its boot medium, and Talos is already installed on nvme1n1"; !strings.Contains(out.String(), s) {
		t.Errorf("it doesn't say %q:\n%s", s, out)
	}

	l.wantInstalled()
}
