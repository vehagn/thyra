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

// gitRepo is the lab's git repo of its machineconfig/ folder, in the lab folder, so the
// scenarios after sync (and `just lab e2e <scenario>` on its own) carry on from the same
// history.
type gitRepo struct {
	dir string
}

func (l *lab) repo(t *testing.T) *gitRepo {
	t.Helper()

	base := filepath.Join(l.dir, "repo")
	r := &gitRepo{dir: filepath.Join(base, "repo")}

	if _, err := os.Stat(filepath.Join(r.dir, ".git")); err == nil {
		return r
	}

	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}

	run(t, "cp", "-R", l.talosDir, filepath.Join(r.dir, "machineconfig"))
	r.git(t, "init", "-q", "-b", "main")
	r.git(t, "config", "user.name", "Thyra lab")
	r.git(t, "config", "user.email", "lab@thyra.invalid")
	// Whatever signs this user's commits elsewhere (an agent, a password manager).
	r.git(t, "config", "commit.gpgsign", "false")
	r.commit(t, "lab: the enrolled cluster")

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

// commit commits everything.
func (r *gitRepo) commit(t *testing.T, msg string) {
	t.Helper()
	r.git(t, "add", "-A")

	r.git(t, "commit", "-q", "--allow-empty", "-m", msg)
}

func (l *lab) reconcileArgs(r *gitRepo) []string {
	return l.reconcileArgsIn(r, filepath.Join(l.dir, "thyra-state"))
}

func (l *lab) reconcileArgsIn(r *gitRepo, stateDir string) []string {
	return []string{"--repo", r.dir, "--branch", "main",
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

// scenarioSync: Thyra acts only on what is committed. A changed file leaves the plan as it
// was; the commit that sets a sysctl is planned as an apply on every node, rolls out, and
// the value shows up on every node.
func scenarioSync(t *testing.T, l *lab) {
	requireCommand(t, l, "plan")

	nodes := l.enrolled(t)
	r := l.repo(t)

	t.Log("The enrolled cluster, committed: Thyra plans it")

	p, err := l.plan(t, r)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.State == "refused" {
		t.Fatalf("the commit was not accepted: state %s, %s", p.State, p.Error)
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

	before := p.Commit

	if p, err = l.plan(t, r); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.Commit != before {
		t.Fatalf("a change that isn't committed moved the plan from %s to %s", before, p.Commit)
	}

	r.commit(t, "lab: set "+sysctlParam+" "+value)
	t.Log("The change is committed: Thyra plans it")

	if p, err = l.plan(t, r); err != nil {
		t.Fatalf("plan: %v", err)
	}

	if p.State == "refused" || p.Commit != r.head(t) {
		t.Fatalf("the new commit was not planned: state %s, commit %s: %s", p.State, p.Commit, p.Error)
	}

	requireCommand(t, l, "sync")

	ro := l.sync(t, r)
	if ro.State != "done" && ro.State != "idle" {
		t.Fatalf("sync ended %s at %s/%s: %s", ro.State, ro.Node, ro.Step, ro.Error)
	}

	l.waitSysctl(t, nodes, value)
	l.wantIdle(t, r)
}
