package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/plan"
)

// askBoot is what a boot medium does on an installed machine.
func (e *testEnv) askBoot(addr string, req protocol.Request) protocol.Answer {
	e.t.Helper()

	body, err := json.Marshal(req)
	if err != nil {
		e.t.Fatal(err)
	}

	r, _ := http.NewRequest(http.MethodPost, e.srv.URL+protocol.Path, bytes.NewReader(body))
	r.Header.Set("From", addr)

	resp, err := e.srv.Client().Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()

	var a protocol.Answer
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&a) != nil {
		e.t.Fatalf("%s: %s", protocol.Path, resp.Status)
	}

	return a
}

// An installed machine starts its disk unless we wait for it, and is wiped once for each yes.
func TestAskBoot(t *testing.T) {
	e := newTestEnv(t)
	req := protocol.Request{UUID: testUUID, Token: testNodeToken, Start: "one", Disks: []protocol.Disk{{Name: "nvme1n1"}}}

	want := func(what, do string, req protocol.Request) {
		t.Helper()

		if a := e.askBoot("", req); a.Do != do {
			t.Errorf("%s: %q, want %q", what, a.Do, do)
		}
	}

	want("nobody waits for it", protocol.Start, req)

	e.store.Expect(func(uuid, hash string) bool { return uuid == testUUID && hash == HashToken(testNodeToken) })

	stranger := req
	stranger.Token = "another"
	want("with another token", protocol.Start, stranger)

	stranger.Token = ""
	want("without a token", protocol.Start, stranger)

	want("we wait for it", protocol.Wait, req)

	asks := e.store.Asking()
	if len(asks) != 1 || asks[0].disks[0].Name != "nvme1n1" {
		t.Fatalf("asking: %+v", asks)
	}

	e.store.AnswerBoot(asks[0], protocol.Answer{Do: protocol.Wipe, Disks: []string{"nvme1n1"}})
	want("after a yes", protocol.Wipe, req)
	want("if the answer got lost", protocol.Wipe, req)

	again := req
	again.Start = "two"
	want("restarted, and still installed", protocol.Wait, again)

	// An answer to what it asked before it restarted is of no use.
	e.store.AnswerBoot(asks[0], protocol.Answer{Do: protocol.Wipe})
	want("a late yes", protocol.Wait, again)

	e.now = e.now.Add(askedWithin)

	if asks := e.store.Asking(); len(asks) != 0 {
		t.Errorf("it's off, but still asks: %+v", asks)
	}

	e.store.Expect(nil)

	again.Start = "three"
	want("we're done waiting", protocol.Start, again)

	resp, err := e.srv.Client().Post(e.srv.URL+protocol.Path, "application/json", strings.NewReader(`{"uuid":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("nonsense: %s", resp.Status)
	}
}

// startsFromMedium has an installed machine start from its boot medium, until it's told what to do. It
// returns what that was.
func (l *lab) startsFromMedium(m *bootedMachine, serial string) <-chan string {
	installed := m.config

	l.mu.Lock()
	m.config = nil // Talos doesn't answer there
	m.off = true
	l.mu.Unlock()

	l.starts++
	start := strconv.Itoa(l.starts)
	told := make(chan string, 1)

	go func() {
		for range 300 {
			a := l.askBoot(m.dhcp, protocol.Request{
				UUID: m.uuid, Token: m.token, Start: start, Disks: []protocol.Disk{{Name: "nvme1n1", Model: "KINGSTON", Serial: serial, Bytes: 240e9}},
			})
			if a.Do == protocol.Wait || a.Do == protocol.Start && !l.waited(m, start) {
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

// waited reports whether somebody has waited for the machine, which starts its disk before that.
func (l *lab) waited(m *bootedMachine, start string) bool {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()

	a := l.store.asking[rowKey{m.uuid, HashToken(m.token)}]

	return a != nil && a.start == start
}

// A machine that started from its boot medium is installed again from there: a control plane, which can't leave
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

	out := captureUI(t)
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

	if node3.token != token || l.machineDoc("node-3").TokenSHA256 != HashToken(token) {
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
	l := newCluster(t, true, 1, 1)
	out := captureUI(t)

	m := l.machine(sharedToken, "4c4c4544-0042-3510-8052-b4c04f4d9999", "192.0.2.150")
	m.disk("nvme1n1").Serial = "50026B7687000002"
	l.machines = append(l.machines, m)

	told := l.startsFromMedium(m, "50026B7687000002")
	member := make(chan string, 1)

	err := l.node("add", []string{worker, "y", likeTheOthers, noExtension, commitMachines}, func(ctx context.Context, b *bootstrapper) error {
		b.o.sharedISO = true

		go func() {
			for l.wantsNobody() {
				time.Sleep(50 * time.Millisecond)
			}

			member <- l.askBoot(l.machines[0].dhcp, protocol.Request{UUID: l.machines[0].uuid, Token: m.token, Start: "x"}).Do
		}()

		return b.add(ctx, []string{"node-2"})
	})
	if err != nil {
		t.Log(out)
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

// wantsNobody reports whether we don't wait for any machine yet.
func (l *lab) wantsNobody() bool {
	l.store.mu.Lock()
	defer l.store.mu.Unlock()

	return l.store.wanted == nil
}
