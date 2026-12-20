//go:build e2e

package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
)

// The sysctl the scenarios change to see a config reach the nodes. Each scenario sets its
// own value, so a node that kept an old one stands out.
const sysctlParam = "net.ipv4.tcp_keepalive_time"

func (r *gitRepo) setSysctl(t *testing.T, value string) {
	t.Helper()
	r.write(t, "talos/common/lab-sysctl.yaml",
		fmt.Sprintf("apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  %s: %q\n", sysctlParam, value))
}

func (l *lab) readFile(t *testing.T, n labNode, path string) (string, error) {
	t.Helper()

	out, err := l.talosctl(t, "-n", n.addr, "-e", n.addr, "read", path)

	return strings.TrimSpace(string(out)), err
}

func (l *lab) sysctl(t *testing.T, n labNode) string {
	t.Helper()

	v, err := l.readFile(t, n, "/proc/sys/"+strings.ReplaceAll(sysctlParam, ".", "/"))
	if err != nil {
		t.Fatalf("reading %s on %s: %v", sysctlParam, n.name, err)
	}

	return v
}

func (l *lab) waitSysctl(t *testing.T, nodes []labNode, value string) {
	t.Helper()

	for _, n := range nodes {
		eventually(t, n.name+" to have "+sysctlParam+" = "+value, 2*time.Minute, 5*time.Second, func() error {
			if got := l.sysctl(t, n); got != value {
				return fmt.Errorf("it is %q", got)
			}

			return nil
		})
	}
}

func (l *lab) wantSysctl(t *testing.T, nodes []labNode, value, why string) {
	t.Helper()

	for _, n := range nodes {
		if got := l.sysctl(t, n); got != value {
			t.Fatalf("%s has %s = %s, want %s: %s", n.name, sysctlParam, got, value, why)
		}
	}
}

// wantIdle: nothing left to do, so the next plan has no action for any machine.
func (l *lab) wantIdle(t *testing.T, r *gitRepo) {
	t.Helper()
	t.Log("Nothing left to do: the next plan is idle")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	for _, m := range p.Machines {
		if m.Action != "none" {
			t.Fatalf("%s still plans %s", m.Name, m.Action)
		}
	}
}

// syncCmd is `thyra sync` with the lab's bundle, its log going to the test log when done.
func (l *lab) syncCmd(r *gitRepo, stdout, stderr *bytes.Buffer) *exec.Cmd {
	cmd := exec.Command(l.thyraBin, append([]string{"sync", "--secrets", l.secrets}, l.reconcileArgs(r)...)...)
	cmd.Stdout, cmd.Stderr = stdout, stderr

	return cmd
}

// sync runs `thyra sync` to the end and returns the rollout it printed. It exits 1 when
// the rollout didn't finish, which the caller judges from the rollout.
func (l *lab) sync(t *testing.T, r *gitRepo) *rolloutStatus {
	t.Helper()

	var stdout, stderr bytes.Buffer

	err := l.syncCmd(r, &stdout, &stderr).Run()

	return syncResult(t, &stdout, &stderr, err)
}

func syncResult(t *testing.T, stdout, stderr *bytes.Buffer, err error) *rolloutStatus {
	t.Helper()
	t.Logf("thyra sync log:\n%s", stderr.String())

	var ro rolloutStatus
	if jerr := json.Unmarshal(stdout.Bytes(), &ro); jerr != nil {
		t.Fatalf("thyra sync: %v, output %q (%v)", err, stdout.String(), jerr)
	}

	t.Logf("thyra sync: %s (done %v) %s", ro.State, ro.Done, ro.Error)

	return &ro
}

func names(nodes []labNode) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.name
	}

	return out
}

func gateYAML(extra string) string {
	return "gateTimeout: 10m\ngates:\n  - type: etcd\n  - type: nodes\n" + extra
}

// rolloutYAML is a RolloutPolicy with this spec.
func rolloutYAML(spec string) string {
	return "apiVersion: thyroros.dev/v1alpha1\nkind: RolloutPolicy\nmetadata:\n  name: rollout\nspec:\n" +
		regexp.MustCompile(`(?m)^`).ReplaceAllString(strings.TrimRight(spec, "\n"), "  ") + "\n"
}

// scenarioGates: a rollout goes one node at a time, and only while every gate passes.
// A gate the test holds shut stops the rollout before the first node, with no node
// changed; opening it lets the rollout finish, in order. Then rollout.yaml's paused stops
// syncs from changing anything until it is lifted.
func scenarioGates(t *testing.T, l *lab) {
	requireCommand(t, l, "sync")

	nodes := l.enrolled(t)
	r := l.repo(t)

	var open atomic.Bool

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if open.Load() {
			_, _ = io.WriteString(w, "open\n")

			return
		}

		http.Error(w, "held shut by the e2e test", http.StatusServiceUnavailable)
	})}

	go func() { _ = srv.Serve(ln) }()

	t.Cleanup(func() { _ = srv.Close() })

	gate := fmt.Sprintf("  - name: lab-switch\n    type: http\n    url: http://%s/\n", ln.Addr())
	before := l.sysctl(t, nodes[0])

	t.Log("A commit adds a gate that answers 503, and changes the sysctl")
	r.write(t, "talos/rollout.yaml", rolloutYAML(gateYAML(gate)))
	r.setSysctl(t, "602")
	r.commit(t, r.trusted, "lab: a gate the test holds shut, and "+sysctlParam+" 602")

	var stdout, stderr bytes.Buffer

	cmd := l.syncCmd(r, &stdout, &stderr)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	t.Cleanup(func() { _ = cmd.Process.Kill() })

	eventually(t, "the rollout to block on lab-switch", 5*time.Minute, 2*time.Second, func() error {
		select {
		case err := <-exited:
			syncResult(t, &stdout, &stderr, err)
			t.Fatal("sync ended while the gate was shut")
		default:
		}

		s, err := l.status(t, r)
		if err != nil {
			return err
		}

		if s.State != "blocked" {
			return fmt.Errorf("%s at %s/%s", s.State, s.Node, s.Step)
		}

		if s.Node != nodes[0].name || s.Step != "gate_before" {
			t.Fatalf("blocked at %s/%s, want %s/gate_before", s.Node, s.Step, nodes[0].name)
		}

		for _, g := range s.Gates {
			t.Logf("  gate %s ok=%v: %s", g.Name, g.OK, g.Detail)
		}

		return nil
	})

	l.wantSysctl(t, nodes, before, "the gate is shut, so no node may change")

	t.Log("Open the gate: the rollout carries on, one node after the other")
	open.Store(true)

	select {
	case err := <-exited:
		ro := syncResult(t, &stdout, &stderr, err)
		if ro.State != "done" {
			t.Fatalf("sync ended %s at %s/%s: %s", ro.State, ro.Node, ro.Step, ro.Error)
		}

		if !slices.Equal(ro.Done, names(nodes)) {
			t.Fatalf("done %v, want %v in that order", ro.Done, names(nodes))
		}
	case <-time.After(15 * time.Minute):
		t.Fatal("sync didn't finish 15m after the gate opened")
	}

	l.waitSysctl(t, nodes, "602")

	t.Log("paused: true in rollout.yaml: Thyra plans, but a sync changes nothing")
	r.write(t, "talos/rollout.yaml", rolloutYAML("paused: true\n"+gateYAML(gate)))
	r.setSysctl(t, "603")
	r.commit(t, r.trusted, "lab: pause, and "+sysctlParam+" 603")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.State != "paused" {
		t.Fatalf("plan state %q, want paused", p.State)
	}

	if ro := l.sync(t, r); ro.State != "paused" {
		t.Fatalf("sync while paused ended %s, want paused", ro.State)
	}

	l.wantSysctl(t, nodes, "602", "the rollout is paused")

	t.Log("Lift the pause: the change rolls out")
	r.write(t, "talos/rollout.yaml", rolloutYAML(gateYAML(gate)))
	r.commit(t, r.trusted, "lab: resume")

	if ro := l.sync(t, r); ro.State != "done" {
		t.Fatalf("sync ended %s at %s/%s: %s", ro.State, ro.Node, ro.Step, ro.Error)
	}

	l.waitSysctl(t, nodes, "603")

	// Later scenarios shouldn't depend on the test's HTTP server.
	if err := os.Remove(filepath.Join(r.dir, "talos", "rollout.yaml")); err != nil {
		t.Fatal(err)
	}

	r.commit(t, r.trusted, "lab: default gates again")
	l.wantIdle(t, r)
}

// scenarioUpgrade: a new schematic in cluster.yaml is an upgrade. Thyra drains each node,
// upgrades it with the factory installer, waits for it to come back on a new boot, and
// uncordons it, one node at a time. The new schematic adds a kernel argument, so the
// upgrade shows in /proc/cmdline.
func scenarioUpgrade(t *testing.T, l *lab) {
	requireCommand(t, l, "sync")

	if l.upgradeSchematic == "" {
		t.Skip("LAB_UPGRADE_SCHEMATIC_ID is not set: the lab is from an older `just lab up`")
	}

	nodes := l.enrolled(t)
	r := l.repo(t)

	boots := map[string]string{}

	for _, n := range nodes {
		id, err := l.readFile(t, n, "/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatalf("boot id of %s: %v", n.name, err)
		}

		boots[n.name] = id
	}

	path := filepath.Join(r.dir, "talos", "cluster.yaml")

	clusters, err := v1alpha1.DecodeFile(path, v1alpha1.KindCluster, func() *v1alpha1.Cluster { return &v1alpha1.Cluster{} })
	if err != nil || len(clusters) != 1 {
		t.Fatalf("cluster.yaml: %v", err)
	}

	c := clusters[0]
	c.Spec.Talos.Schematic.Customization.ExtraKernelArgs = append(c.Spec.Talos.Schematic.Customization.ExtraKernelArgs, "thyra.lab=upgraded")

	// The lab registered this schematic with the Image Factory: Thyra must arrive at the same ID.
	if id, err := c.Spec.Talos.SchematicID(); err != nil || id != l.upgradeSchematic {
		t.Fatalf("the upgrade schematic's ID is %s (%v), the Image Factory said %s", id, err, l.upgradeSchematic)
	}

	data, err := v1alpha1.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}

	t.Logf("cluster.yaml gets the upgrade schematic %s", l.upgradeSchematic)
	r.write(t, "talos/cluster.yaml", string(data))
	r.commit(t, r.trusted, "lab: upgrade to the schematic with thyra.lab=upgraded")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	for _, m := range p.Machines {
		if m.Action != "upgrade" {
			t.Fatalf("%s plans %s, want upgrade", m.Name, m.Action)
		}
	}

	ro := l.sync(t, r)
	if ro.State != "done" {
		t.Fatalf("sync ended %s at %s/%s: %s", ro.State, ro.Node, ro.Step, ro.Error)
	}

	if !slices.Equal(ro.Done, names(nodes)) {
		t.Fatalf("done %v, want %v in that order", ro.Done, names(nodes))
	}

	for _, n := range nodes {
		id, err := l.readFile(t, n, "/proc/sys/kernel/random/boot_id")
		if err != nil {
			t.Fatalf("boot id of %s: %v", n.name, err)
		}

		if id == boots[n.name] {
			t.Fatalf("%s did not reboot", n.name)
		}

		cmdline, err := l.readFile(t, n, "/proc/cmdline")
		if err != nil {
			t.Fatalf("cmdline of %s: %v", n.name, err)
		}

		if !strings.Contains(cmdline, "thyra.lab=upgraded") {
			t.Fatalf("%s booted without thyra.lab=upgraded: %s", n.name, cmdline)
		}

		t.Logf("  %s rebooted with thyra.lab=upgraded", n.name)
	}

	l.wantIdle(t, r)
}

// scenarioHandover: the laptop's Thyra hands its state to another Thyra (in the real
// world the one in the cluster; here a second `thyra serve` following the same repo).
// The laptop's syncs are refused from then on. Lent the bundle, the new Thyra syncs the
// next commit by itself.
func scenarioHandover(t *testing.T, l *lab) {
	requireCommand(t, l, "handover")

	nodes := l.enrolled(t)
	r := l.repo(t)

	// The laptop is a copy of the lab's state folder, so the scenarios before this one
	// can run again on the same lab afterwards.
	laptop := filepath.Join(t.TempDir(), "laptop-state")
	run(t, "cp", "-R", filepath.Join(l.dir, "thyra-state"), laptop)

	cluster := filepath.Join(t.TempDir(), "cluster-state")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := ln.Addr().String()
	_ = ln.Close()

	token := make([]byte, 16)
	_, _ = rand.Read(token)
	adminToken := hex.EncodeToString(token)
	url := "http://" + addr

	logFile, err := os.Create(filepath.Join(l.dir, "thyra-cluster.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()

	t.Logf("The cluster's Thyra: %s, following the same repo, state in its own folder", url)

	srv := exec.Command(l.thyraBin, "serve", "--listen", addr, "--data", t.TempDir(),
		"--admin-token-sha256", hash(adminToken), "--interval", "5s",
		"--repo", r.dir, "--branch", "main", "--allowed-signers", r.allowed, "--state-dir", cluster)
	srv.Env = append(os.Environ(), "THYRA_TLS=off")
	srv.Stdout, srv.Stderr = logFile, logFile

	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = srv.Process.Kill()
		_ = srv.Wait()

		if t.Failed() {
			if log, err := os.ReadFile(logFile.Name()); err == nil {
				t.Logf("cluster Thyra log:\n%s", log)
			}
		}
	})

	get := func(path string, v any) error {
		req, _ := http.NewRequest(http.MethodGet, url+path, nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)

		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()

		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("%s: %d %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
		}

		return json.Unmarshal(body, v)
	}

	eventually(t, "the cluster's Thyra to have a plan", 2*time.Minute, 2*time.Second, func() error {
		var p plan

		return get("/v1/plan", &p)
	})

	t.Log("Hand over from the laptop")
	out := run(t, l.thyraBin, "handover", "--url", url, "--token", adminToken, "--state-dir", laptop)
	t.Logf("  %s", strings.TrimSpace(string(out)))

	t.Log("The laptop refuses to sync from now on")

	_, err = tryRun(t, l.thyraBin, append([]string{"sync", "--secrets", l.secrets}, l.reconcileArgsIn(r, laptop)...)...)
	if err == nil || !strings.Contains(err.Error(), "handed over") {
		t.Fatalf("sync from the laptop after the handover: %v, want refused as handed over", err)
	}

	eventually(t, "the cluster's Thyra to plan nothing to do", 2*time.Minute, 2*time.Second, func() error {
		var p plan
		if err := get("/v1/plan", &p); err != nil {
			return err
		}

		for _, m := range p.Machines {
			if m.Action != "none" {
				return fmt.Errorf("%s plans %s", m.Name, m.Action)
			}
		}

		return nil
	})

	t.Log("A new commit, and the cluster's Thyra is lent the bundle: it syncs by itself")
	r.setSysctl(t, "604")
	r.commit(t, r.trusted, "lab: "+sysctlParam+" 604, synced by the cluster's Thyra")
	head := r.head(t)

	run(t, l.thyraBin, "unlock", "--url", url, "--token", adminToken, "--secrets", l.secrets, "--ttl", "30m")
	t.Cleanup(func() { _, _ = tryRun(t, l.thyraBin, "lock", "--url", url, "--token", adminToken) })

	eventually(t, "the cluster's Thyra to roll out "+head[:12], 10*time.Minute, 5*time.Second, func() error {
		var ro rolloutStatus
		if err := get("/v1/rollout", &ro); err != nil {
			return err
		}

		if ro.State == "failed" {
			t.Fatalf("rollout failed at %s/%s: %s", ro.Node, ro.Step, ro.Error)
		}

		if ro.Commit != head || ro.State != "done" {
			return fmt.Errorf("%s at %s/%s for %.12s", ro.State, ro.Node, ro.Step, ro.Commit)
		}

		return nil
	})

	l.waitSysctl(t, nodes, "604")
	run(t, l.thyraBin, "lock", "--url", url, "--token", adminToken)
}

// scenarioReset: thyra node reset wipes the last machine's STATE and EPHEMERAL partitions
// after it drained and left etcd. Talos stays installed, so it reboots from its disk into
// maintenance mode; the state folder forgets it, and the next plan installs it again.
// It runs last: the lab has one control plane fewer afterwards.
func scenarioReset(t *testing.T, l *lab) {
	requireCommand(t, l, "node")

	nodes := l.enrolled(t)
	r := l.repo(t)
	last, first := nodes[len(nodes)-1], nodes[0]

	t.Logf("Reset %s: STATE and EPHEMERAL, graceful, reboot into maintenance mode", last.name)

	out, err := tryRun(t, l.thyraBin, "node", "reset", last.name, "--system-labels-to-wipe", "STATE,EPHEMERAL", "--wait", "--yes",
		"--secrets", l.secrets, "--repo", r.dir, "--branch", "main", "--allowed-signers", r.allowed,
		"--state-dir", filepath.Join(l.dir, "thyra-state"))
	if err != nil {
		t.Fatalf("node reset: %v\n%s", err, out)
	}

	t.Logf("  %s", strings.ReplaceAll(strings.TrimSpace(string(out)), "\n", "\n  "))

	// Only a machine without a config answers without a client certificate, as the Talos
	// docs show for maintenance mode.
	t.Logf("%s answers in maintenance mode, without a client certificate", last.name)

	if out, err := tryRun(t, "talosctl", "-n", last.addr, "-e", last.addr, "get", "disks", "--insecure"); err != nil {
		t.Fatalf("talosctl get disks --insecure: %v\n%s", err, out)
	}

	t.Logf("It left etcd: %s lists the others only", first.name)

	eventually(t, last.name+" gone from etcd", 2*time.Minute, 5*time.Second, func() error {
		out, err := l.talosctl(t, "-n", first.addr, "-e", first.addr, "etcd", "members")
		if err != nil {
			return err
		}

		if strings.Contains(string(out), last.name) {
			return fmt.Errorf("still a member:\n%s", out)
		}

		return nil
	})

	t.Log("The state folder forgot it: the next plan installs it")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatal(err)
	}

	for _, m := range p.Machines {
		if m.Name == last.name && m.Action != "install" {
			t.Fatalf("%s plans %s after its reset, want install", m.Name, m.Action)
		}
	}
}
