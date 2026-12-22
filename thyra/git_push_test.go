package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/workspace"
)

// GitHub's and GitLab's hints to open a pull (merge) request go; anything else the
// remote says stays.
func TestPushFilter(t *testing.T) {
	in := "remote: \n" +
		"remote: Create a pull request for 'feature/new-homelab' on GitHub by visiting:\n" +
		"remote:      https://github.com/vehagn/homelab/pull/new/feature/new-homelab\n" +
		"remote: \n" +
		"remote: To create a merge request for x, visit:\n" +
		"remote:   https://gitlab.com/a/b/-/merge_requests/new?merge_request%5Bsource_branch%5D=x\n" +
		"remote: warning: File big.iso is 52.00 MB\n" +
		"error: failed to push some refs"

	var out bytes.Buffer

	f := &pushFilter{w: &out}
	// In pieces, as a pipe hands them over.
	for _, piece := range []string{in[:7], in[7:90], in[90:]} {
		f.Write([]byte(piece))
	}

	f.flush()

	want := "remote: warning: File big.iso is 52.00 MB\nerror: failed to push some refs"
	if out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
}

// commitAndPush with --yes shows what it commits, commits it, and pushes the branch to
// origin. Whether the commit is signed is git's own setting.
func TestCommitAndPushShowsTheCommit(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}

	isolateGit(t)

	home := t.TempDir()
	key := filepath.Join(home, "id_ed25519")
	remote := filepath.Join(home, "remote.git")
	dir := filepath.Join(home, "repo")

	run := func(name string, args ...string) string {
		t.Helper()

		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}

		return string(out)
	}

	run("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key)
	run("git", "init", "-q", "--bare", remote)
	run("git", "init", "-q", "-b", "feature/x", dir)

	for _, kv := range [][2]string{
		{"user.name", "Dev"}, {"user.email", "dev@example.com"}, {"gpg.format", "ssh"},
		{"gpg.ssh.program", "ssh-keygen"}, {"user.signingkey", key + ".pub"}, {"commit.gpgsign", "true"},
	} {
		run("git", "-C", dir, "config", kv[0], kv[1])
	}

	run("git", "-C", dir, "remote", "add", "origin", remote)

	if err := os.MkdirAll(filepath.Join(dir, "machineconfig"), 0o755); err != nil {
		t.Fatal(err)
	}

	for name, content := range map[string]string{"machineconfig/cluster.yaml": "kind: Cluster\n", ".gitignore": ".thyra/\n", "other.txt": "not mine\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// What you staged yourself stays staged, and out of the commit.
	run("git", "-C", dir, "add", "other.txt")

	if err := os.MkdirAll(filepath.Join(dir, "clusters", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	w := newTestWorkspace(t, dir, "feature/x")
	b := &bootstrapper{o: &bootstrapOptions{noPush: true}, p: &prompter{yes: true}, w: w, g: gitRepo{dir: dir}}

	// --no-push: a commit here only, which is all Thyra on this machine reads.
	if err := b.commitAndPush("thyra bootstrap: cluster test"); err != nil {
		t.Fatal(err)
	}

	if files := run("git", "-C", dir, "show", "--name-only", "--format=", "HEAD"); strings.Contains(files, "other.txt") || !strings.Contains(files, "machineconfig/cluster.yaml") {
		t.Errorf("committed: %s", files)
	}

	if staged := run("git", "-C", dir, "diff", "--cached", "--name-only"); staged != "other.txt\n" {
		t.Errorf("staged after the commit: %q", staged)
	}

	if commit := run("git", "-C", dir, "cat-file", "commit", "HEAD"); !strings.Contains(commit, "BEGIN SSH SIGNATURE") {
		t.Errorf("git signs commits here (commit.gpgsign), and this one isn't:\n%s", commit)
	}

	if b.g.pushed("feature/x") {
		t.Fatal("pushed with --no-push")
	}

	// Flux pulls from origin: with --no-push it waits for a later run...
	if ok, err := b.fluxCanPull(); ok || err != nil {
		t.Fatalf("fluxCanPull with --no-push: %v, %v", ok, err)
	}

	// ...and without, it pushes first.
	b.o.noPush = false

	if ok, err := b.fluxCanPull(); !ok || err != nil {
		t.Fatalf("fluxCanPull: %v, %v", ok, err)
	}

	head := strings.TrimSpace(run("git", "-C", dir, "rev-parse", "HEAD"))
	if got := strings.TrimSpace(run("git", "--git-dir", remote, "rev-parse", "feature/x")); got != head {
		t.Errorf("remote feature/x is %s, want %s", got, head)
	}

	if !b.g.pushed("feature/x") {
		t.Error("pushed() after the push")
	}

	// --yes without --no-push pushes the commit it makes. Git set not to sign: unsigned.
	run("git", "-C", dir, "config", "commit.gpgsign", "false")

	if err := os.WriteFile(filepath.Join(dir, "machineconfig/cluster.yaml"), []byte("kind: Cluster\n# more\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := b.commitAndPush("thyra bootstrap: more"); err != nil {
		t.Fatal(err)
	}

	head = strings.TrimSpace(run("git", "-C", dir, "rev-parse", "HEAD"))
	if got := strings.TrimSpace(run("git", "--git-dir", remote, "rev-parse", "feature/x")); got != head {
		t.Errorf("remote feature/x is %s, want %s", got, head)
	}

	if commit := run("git", "-C", dir, "cat-file", "commit", "HEAD"); strings.Contains(commit, "SIGNATURE") {
		t.Errorf("signed although git doesn't sign here:\n%s", commit)
	}

	// Nothing new: no commit, no push, no error.
	if err := b.commitAndPush("again"); err != nil {
		t.Fatal(err)
	}

	if got := strings.TrimSpace(run("git", "-C", dir, "rev-parse", "HEAD")); got != head {
		t.Error("committed without a change of its own")
	}

	// A file that is gone goes from the commit too.
	if err := os.Remove(filepath.Join(dir, "machineconfig/cluster.yaml")); err != nil {
		t.Fatal(err)
	}

	if err := b.commitAndPush("thyra node remove: node-1"); err != nil {
		t.Fatal(err)
	}

	if files := run("git", "-C", dir, "ls-tree", "-r", "--name-only", "HEAD"); files != ".gitignore\n" {
		t.Errorf("left in the commit: %s", files)
	}
}

// isolateGit keeps this machine's own git config (a signing key, say) out of a test.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func newTestWorkspace(t *testing.T, root, branch string) *workspace.Workspace {
	t.Helper()

	return &workspace.Workspace{Root: root, Context: &v1alpha1.Context{
		Spec: v1alpha1.ContextSpec{Repository: v1alpha1.RepositorySpec{Branch: branch, Path: "machineconfig"}},
	}}
}

// A bootstrap that asked nothing shows the settings it goes by; with --yes it goes on.
func TestReviewSettings(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "machineconfig"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, testdocs.ClusterPath), []byte(testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7")), 0o644); err != nil {
		t.Fatal(err)
	}

	w := newTestWorkspace(t, dir, "main")

	ok, err := reviewSettings(&prompter{yes: true}, w)
	if err != nil || !ok {
		t.Fatalf("reviewSettings: %v, %v", ok, err)
	}

	if got := cniSummary(w); !strings.HasPrefix(got, "Flannel") {
		t.Errorf("no Cilium files: %s", got)
	}

	if err := os.MkdirAll(filepath.Join(dir, "bootstrap"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "bootstrap", "10-cilium.yaml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if got := cniSummary(w); got != "Cilium (bootstrap/10-cilium.yaml)" {
		t.Errorf("with bootstrap/10-cilium.yaml: %s", got)
	}
}

// HeimdallOS is what init writes unless told otherwise, each with its own versions.
func TestDistributionDefaults(t *testing.T) {
	for _, tc := range []struct {
		args                []string
		dist, version, exts string
	}{
		{nil, distro.HeimdallOS, distro.DefaultHeimdallOSVersion, distro.DefaultHeimdallOSExtensions},
		{[]string{"--distribution", "talos"}, distro.Talos, defaultTalosVersion(), ""},
		{[]string{"--talos-version", "v1.15.0-heimdall.9"}, distro.HeimdallOS, "v1.15.0-heimdall.9", distro.DefaultHeimdallOSExtensions},
	} {
		var o bootstrapOptions

		fs := bootstrapFlags("init", initUsage, &o, false)
		if err := parseBootstrap(fs, &o, tc.args); err != nil {
			t.Fatal(err)
		}

		if o.distribution != tc.dist || o.talosVersion != tc.version || o.extensions != tc.exts {
			t.Errorf("%v: %s %s %s", tc.args, o.distribution, o.talosVersion, o.extensions)
		}
	}
}

// The bootstrap folder's files: every document an object, empty and comment-only ones
// skipped, and one without a name refused.
func TestDecodeManifests(t *testing.T) {
	objs, err := decodeManifests([]byte("# a comment\n---\napiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: a\n  namespace: kube-system\n---\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: b\n"))
	if err != nil || len(objs) != 2 || objs[1].GetKind() != "Job" || objs[0].GetNamespace() != "kube-system" {
		t.Fatalf("%v, %v", objs, err)
	}

	if _, err := decodeManifests([]byte("apiVersion: v1\nkind: ConfigMap\n")); err == nil {
		t.Error("no name should be an error")
	}
}
