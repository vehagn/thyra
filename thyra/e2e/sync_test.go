//go:build e2e

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// What `thyra plan --output json` and `thyra status --output json` print (plan.Plan and
// state.Rollout). Kept apart from Thyra's types on purpose: this is the CLI as a user
// sees it, and a change to it should break this test.
type plan struct {
	Commit   string        `json:"commit"`
	Signer   string        `json:"signer"`
	State    string        `json:"state"` // idle, waiting_for_sync, refused, paused
	Error    string        `json:"error"`
	Machines []planMachine `json:"machines"`
}

type planMachine struct {
	Name   string `json:"name"`
	Action string `json:"action"` // none, install, apply, upgrade, remove
}

type rolloutStatus struct {
	Commit string   `json:"commit"`
	State  string   `json:"state"` // idle, waiting_for_sync, refused, paused, running, blocked, done, failed
	Node   string   `json:"node"`
	Step   string   `json:"step"` // gate_before, drain, apply, reboot, settle, gate_after
	Done   []string `json:"done"`
	Gates  []struct {
		Name   string `json:"name"`
		OK     bool   `json:"ok"`
		Detail string `json:"detail"`
	} `json:"gates"`
	Error string `json:"error"`
}

// gitRepo is the lab's git repo of its machineconfig/ folder, with a signing key Thyra is told to
// trust and one it isn't. It lives in the lab folder, so the scenarios after sync-signed
// (and `just lab e2e <scenario>` on its own) carry on from the same history.
type gitRepo struct {
	dir, trusted, stranger, allowed string
}

func (l *lab) repo(t *testing.T) *gitRepo {
	t.Helper()

	base := filepath.Join(l.dir, "repo")
	r := &gitRepo{
		dir:      filepath.Join(base, "repo"),
		trusted:  filepath.Join(base, "trusted"),
		stranger: filepath.Join(base, "stranger"),
		allowed:  filepath.Join(base, "allowed_signers"),
	}

	if _, err := os.Stat(filepath.Join(r.dir, ".git")); err == nil {
		return r
	}

	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	for _, key := range []string{r.trusted, r.stranger} {
		_ = os.Remove(key)
		_ = os.Remove(key + ".pub")
		run(t, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", filepath.Base(key), "-f", key)
	}

	pub, err := os.ReadFile(r.trusted + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(r.allowed, []byte("lab@thyra.invalid "+string(pub)), 0o600); err != nil {
		t.Fatal(err)
	}

	run(t, "cp", "-R", l.talosDir, filepath.Join(r.dir, "machineconfig"))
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

// write writes a file of the repo, relative to its root.
func (r *gitRepo) write(t *testing.T, name, content string) {
	t.Helper()

	if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (r *gitRepo) head(t *testing.T) string {
	t.Helper()

	return strings.TrimSpace(string(run(t, "git", "-C", r.dir, "rev-parse", "HEAD")))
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
	return l.reconcileArgsIn(r, filepath.Join(l.dir, "thyra-state"))
}

func (l *lab) reconcileArgsIn(r *gitRepo, stateDir string) []string {
	return []string{"--repo", r.dir, "--branch", "main", "--allowed-signers", r.allowed,
		"--state-dir", stateDir, "--talosconfig", l.talosconfig(), "--output", "json"}
}

func (l *lab) plan(t *testing.T, r *gitRepo) (*plan, error) {
	t.Helper()

	// A refused head still prints its plan, and exits 1. With --detailed-exitcode a plan
	// that changes a machine exits 2, and one that changes nothing 0.
	out, runErr := tryRun(t, l.thyraBin, append([]string{"plan", "--detailed-exitcode"}, l.reconcileArgs(r)...)...)

	var p plan
	if err := json.Unmarshal(out, &p); err != nil {
		return nil, fmt.Errorf("plan output: %w (%v)", err, runErr)
	}

	code := 0
	if exit, ok := errors.AsType[*exec.ExitError](runErr); ok {
		code = exit.ExitCode()
	} else if runErr != nil {
		return nil, runErr
	}

	changes := slices.ContainsFunc(p.Machines, func(m planMachine) bool { return m.Action != "none" })

	switch {
	case p.State == "refused" && code == 1:
	case p.State == "refused":
		return nil, fmt.Errorf("a refused plan exited %d, want 1 (%v)", code, runErr)
	case changes && code == 2, !changes && code == 0:
	default:
		return nil, fmt.Errorf("plan --detailed-exitcode exited %d with changes=%v (%v)", code, changes, runErr)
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
	r := l.repo(t)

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

	const value = "601"

	r.setSysctl(t, value)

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

	r.commit(t, r.trusted, "lab: set "+sysctlParam+" "+value)
	t.Log("The same change signed by the trusted key: accepted again")

	if p, err = l.plan(t, r); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.State == "refused" {
		t.Fatalf("the trusted commit was refused: %s", p.Error)
	}

	requireCommand(t, l, "sync")

	ro := l.sync(t, r)
	if ro.State != "done" && ro.State != "idle" {
		t.Fatalf("sync ended %s at %s/%s: %s", ro.State, ro.Node, ro.Step, ro.Error)
	}

	l.waitSysctl(t, nodes, value)
	l.wantIdle(t, r)
}
