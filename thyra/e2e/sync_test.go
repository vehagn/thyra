//go:build e2e

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The CLI contract agreed with the reconciler work (phase 2 and 3). The scenario skips
// itself until `thyra plan` exists.
type plan struct {
	Commit   string `json:"commit"`
	Signer   string `json:"signer"`
	Machines []struct {
		Name   string `json:"name"`
		Action string `json:"action"` // none, apply, reboot, install, upgrade
	} `json:"machines"`
}

type rolloutStatus struct {
	Commit string `json:"commit"`
	State  string `json:"state"` // idle, waiting_for_sync, running, blocked, done, failed, paused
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

	run(t, "cp", "-R", l.talosDir, filepath.Join(r.dir, "talos"))
	r.git(t, "init", "-q", "-b", "main")
	r.git(t, "config", "user.name", "Thyra lab")
	r.git(t, "config", "user.email", "lab@thyra.invalid")
	r.git(t, "config", "gpg.format", "ssh")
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
		"--state-dir", filepath.Join(l.dir, "thyra-state"), "--output", "json"}
}

func (l *lab) plan(t *testing.T, r *gitRepo) (*plan, error) {
	t.Helper()

	out, err := tryRun(t, l.thyraBin, append([]string{"plan"}, l.reconcileArgs(r)...)...)
	if err != nil {
		return nil, err
	}

	var p plan
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("plan output: %w", err)
	}

	return &p, nil
}

func (l *lab) status(t *testing.T) (*rolloutStatus, error) {
	t.Helper()

	out, err := tryRun(t, l.thyraBin, "status", "--state-dir", filepath.Join(l.dir, "thyra-state"), "--output", "json")
	if err != nil {
		return nil, err
	}

	var s rolloutStatus

	return &s, json.Unmarshal(out, &s)
}

func requireCommand(t *testing.T, l *lab, cmd string) {
	t.Helper()

	out, _ := exec.Command(l.thyraBin, cmd, "--help").CombinedOutput()
	if strings.Contains(strings.ToLower(string(out)), "unknown command") {
		t.Skipf("thyra has no %q command yet", cmd)
	}
}

// scenarioSyncSigned: Thyra applies only commits signed by a key it trusts. An unsigned
// commit, or one signed by another key, is refused and leaves the cluster alone. A
// trusted commit that changes a sysctl is planned as an apply without reboot, synced,
// and the value shows up on every node.
func scenarioSyncSigned(t *testing.T, l *lab) {
	requireCommand(t, l, "plan")

	nodes := l.enrolled(t)
	r := newGitRepo(t, l)

	t.Log("The enrolled cluster as committed: nothing to do")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatalf("plan of a trusted commit: %v", err)
	}

	for _, m := range p.Machines {
		if m.Action != "none" {
			t.Fatalf("%s: action %s on the cluster as enrolled, want none", m.Name, m.Action)
		}
	}

	const param, value = "net.ipv4.tcp_keepalive_time", "601"

	sysctl := fmt.Sprintf("apiVersion: v1alpha1\nkind: SysctlConfig\nparams:\n  %s: %q\n", param, value)
	if err := os.WriteFile(filepath.Join(r.dir, "talos", "common", "lab-sysctl.yaml"), []byte(sysctl), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct{ key, what string }{{"", "unsigned"}, {r.stranger, "signed by an unknown key"}} {
		r.commit(t, c.key, "lab: "+c.what)
		t.Logf("A commit %s: Thyra refuses to plan it", c.what)

		if _, err := l.plan(t, r); err == nil {
			t.Fatalf("Thyra planned a commit %s", c.what)
		}
	}

	r.commit(t, r.trusted, "lab: set "+param)
	t.Log("The same change signed by the trusted key: planned as an apply, no reboot")

	if p, err = l.plan(t, r); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if len(p.Machines) != len(nodes) {
		t.Fatalf("plan has %d machines, want %d", len(p.Machines), len(nodes))
	}

	for _, m := range p.Machines {
		if m.Action != "apply" {
			t.Fatalf("%s: action %s, want apply", m.Name, m.Action)
		}
	}

	run(t, l.thyraBin, append([]string{"sync", "--secrets", l.secrets}, l.reconcileArgs(r)...)...)

	eventually(t, "the rollout to finish", 15*time.Minute, 5*time.Second, func() error {
		s, err := l.status(t)
		if err != nil {
			return err
		}

		switch s.State {
		case "done":
			return nil
		case "failed", "blocked":
			t.Fatalf("rollout %s at %s/%s: %s", s.State, s.Node, s.Step, s.Error)
		}

		return fmt.Errorf("%s at %s/%s", s.State, s.Node, s.Step)
	})

	for _, n := range nodes {
		out, err := l.talosctl(t, "-n", n.addr, "-e", n.addr, "get", "kernelparamstatus", param, "-o", "json")
		if err != nil {
			t.Fatal(err)
		}

		rs, err := resources(out)
		if err != nil || len(rs) == 0 {
			t.Fatalf("%s: no %s: %v", n.name, param, err)
		}

		if got := spec(rs[0], "current"); got != value {
			t.Fatalf("%s: %s is %q, want %q", n.name, param, got, value)
		}

		t.Logf("  %s: %s = %s", n.name, param, value)
	}
}
