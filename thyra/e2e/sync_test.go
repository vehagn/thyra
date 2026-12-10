//go:build e2e

package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// What `thyra plan --output json` and `thyra status --output json` print (plan.Plan and
// state.Rollout). Kept apart from Thyra's types on purpose: this is the CLI as a user
// sees it, and a change to it should break this test.
type plan struct {
	Commit   string `json:"commit"`
	Signer   string `json:"signer"`
	State    string `json:"state"` // idle, waiting_for_sync, refused, paused
	Error    string `json:"error"`
	Machines []struct {
		Name   string `json:"name"`
		Action string `json:"action"` // none, install, apply, upgrade, remove
	} `json:"machines"`
}

type rolloutStatus struct {
	Commit string `json:"commit"`
	State  string `json:"state"` // idle, waiting_for_sync, refused, paused, running, blocked, done, failed
	Node   string `json:"node"`
	Step   string `json:"step"`
	Error  string `json:"error"`
}

// gitRepo is a throwaway repo of the lab's talos/ folder, with a signing key Thyra is told
// to trust and one it isn't.
type gitRepo struct {
	dir, trusted, stranger, allowed string
}

func newGitRepo(t *testing.T, l *lab) *gitRepo {
	t.Helper()

	base := t.TempDir()
	r := &gitRepo{
		dir:      filepath.Join(base, "repo"),
		trusted:  filepath.Join(base, "trusted"),
		stranger: filepath.Join(base, "stranger"),
		allowed:  filepath.Join(base, "allowed_signers"),
	}

	for _, key := range []string{r.trusted, r.stranger} {
		run(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", filepath.Base(key), "-f", key)
	}

	pub, err := os.ReadFile(r.trusted + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(r.allowed, []byte("lab@thyra.invalid "+string(pub)), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	run(t, "cp", "-R", l.talosDir, filepath.Join(r.dir, "talos"))
	r.git(t, "init", "-q", "-b", "main")
	r.git(t, "config", "user.name", "Thyra lab")
	r.git(t, "config", "user.email", "lab@thyra.invalid")
	r.git(t, "config", "gpg.format", "ssh")
	// The lab's own keys, whatever signs this user's commits elsewhere (an agent, a
	// password manager): plain ssh-keygen with the key file.
	r.git(t, "config", "gpg.ssh.program", "ssh-keygen")
	r.commit(t, r.trusted, "lab: the enrolled cluster")

	return r
}

func (r *gitRepo) git(t *testing.T, args ...string) {
	t.Helper()
	run(t, "git", append([]string{"-C", r.dir}, args...)...)
}

// commit commits everything, signed with key, or unsigned when key is "".
func (r *gitRepo) commit(t *testing.T, key, msg string) {
	t.Helper()
	r.git(t, "add", "-A")

	if key == "" {
		r.git(t, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", msg)

		return
	}

	r.git(t, "-c", "user.signingkey="+key, "-c", "commit.gpgsign=true", "commit", "-q", "--allow-empty", "-m", msg)
}

func (l *lab) reconcileArgs(r *gitRepo) []string {
	return []string{"--repo", r.dir, "--branch", "main", "--allowed-signers", r.allowed,
		"--state-dir", filepath.Join(l.dir, "thyra-state"), "--talosconfig", l.talosconfig(), "--output", "json"}
}

func (l *lab) plan(t *testing.T, r *gitRepo) (*plan, error) {
	t.Helper()

	// A refused head still prints its plan, and exits 1.
	out, runErr := tryRun(t, l.thyraBin, append([]string{"plan"}, l.reconcileArgs(r)...)...)

	var p plan
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("plan output: %w (%v)", err, runErr)
	}

	if runErr != nil && p.State != "refused" {
		return nil, runErr
	}

	return &p, nil
}

func (l *lab) status(t *testing.T, r *gitRepo) (*rolloutStatus, error) {
	t.Helper()

	out, err := tryRun(t, l.thyraBin, append([]string{"status"}, l.reconcileArgs(r)...)...)
	if err != nil {
		return nil, err
	}

	var s rolloutStatus

	return &s, json.Unmarshal(out, &s)
}

func hasCommand(l *lab, cmd string) bool {
	out, _ := exec.Command(l.thyraBin, cmd, "--help").CombinedOutput()

	return !strings.Contains(strings.ToLower(string(out)), "unknown command")
}

func requireCommand(t *testing.T, l *lab, cmd string) {
	t.Helper()

	if !hasCommand(l, cmd) {
		t.Skipf("thyra has no %q command yet", cmd)
	}
}

// scenarioSyncSigned: Thyra acts only on commits signed by a key it trusts. An unsigned
// commit, or one signed by another key, is refused. A trusted commit that sets a sysctl is
// planned as an apply on every node, and once Thyra can sync, it rolls out and the value
// shows up on every node.
func scenarioSyncSigned(t *testing.T, l *lab) {
	requireCommand(t, l, "plan")

	nodes := l.enrolled(t)
	r := newGitRepo(t, l)

	t.Log("The enrolled cluster, committed and signed by the trusted key: Thyra accepts it")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.State == "refused" || p.Signer == "" {
		t.Fatalf("a trusted commit was not accepted: state %s, %s", p.State, p.Error)
	}

	// Thyra has no record of these machines yet, and can't read their live configs while
	// locked, so they plan as install until the first sync adopts them.
	for _, m := range p.Machines {
		t.Logf("  %s: %s", m.Name, m.Action)
	}

	if len(p.Machines) != len(nodes) {
		t.Fatalf("plan has %d machines, want %d", len(p.Machines), len(nodes))
	}

	const param, value = "net.ipv4.tcp_keepalive_time", "601"

	sysctl := fmt.Sprintf("apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  %s: %q\n", param, value)
	if err := os.WriteFile(filepath.Join(r.dir, "talos", "common", "lab-sysctl.yaml"), []byte(sysctl), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ key, what string }{{"", "unsigned"}, {r.stranger, "signed by an unknown key"}} {
		r.commit(t, c.key, "lab: "+c.what)
		t.Logf("A commit %s: Thyra refuses it", c.what)

		if p, err = l.plan(t, r); err != nil {
			t.Fatalf("plan: %v", err)
		}

		if p.State != "refused" {
			t.Fatalf("a commit %s got state %q, want refused", c.what, p.State)
		}

		t.Logf("  %s", p.Error)
	}

	r.commit(t, r.trusted, "lab: set "+param)
	t.Log("The same change signed by the trusted key: accepted again")

	if p, err = l.plan(t, r); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.State == "refused" {
		t.Fatalf("the trusted commit was refused: %s", p.Error)
	}

	requireCommand(t, l, "sync")

	var stdout, stderr bytes.Buffer

	sync := exec.Command(l.thyraBin, append([]string{"sync", "--secrets", l.secrets}, l.reconcileArgs(r)...)...)
	sync.Stdout, sync.Stderr = &stdout, &stderr
	err = sync.Run()
	t.Logf("thyra sync log:\n%s", stderr.String())
	t.Logf("thyra sync: %s", stdout.String())

	if err != nil {
		t.Fatalf("thyra sync: %v", err)
	}

	eventually(t, "the rollout to finish", 15*time.Minute, 5*time.Second, func() error {
		s, err := l.status(t, r)
		if err != nil {
			return err
		}

		switch s.State {
		case "done", "idle":
			return nil
		case "failed", "blocked":
			t.Fatalf("rollout %s at %s/%s: %s", s.State, s.Node, s.Step, s.Error)
		}

		return fmt.Errorf("%s at %s/%s", s.State, s.Node, s.Step)
	})

	if after, err := l.plan(t, r); err == nil {
		for _, m := range after.Machines {
			t.Logf("  after sync, %s: %s", m.Name, m.Action)
		}
	}

	proc := "/proc/sys/" + strings.ReplaceAll(param, ".", "/")

	for _, n := range nodes {
		if out, err := l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "machineconfig", "-o", "yaml"); err != nil {
			t.Logf("  %s machine config: %v", n.name, err)
		} else {
			t.Logf("  %s live config has SysctlConfig: %v", n.name, bytes.Contains(out, []byte("kind: SysctlConfig")))
		}

		eventually(t, n.name+" to have "+param+" = "+value, 2*time.Minute, 5*time.Second, func() error {
			out, err := l.talosctl(t, "-n", n.addr, "-e", n.addr, "read", proc)
			if err != nil {
				return err
			}

			if got := strings.TrimSpace(string(out)); got != value {
				return fmt.Errorf("%s is %q", proc, got)
			}

			return nil
		})
	}

	t.Log("Nothing left to do: the next plan is idle")

	if p, err = l.plan(t, r); err != nil {
		t.Fatalf("plan: %v", err)
	}

	for _, m := range p.Machines {
		if m.Action != "none" {
			t.Fatalf("after the sync, %s still plans %s", m.Name, m.Action)
		}
	}
}
