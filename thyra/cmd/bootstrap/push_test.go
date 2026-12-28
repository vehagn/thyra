package bootstrap

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
)

// commitAndPush with --yes shows what it commits, commits it, and pushes the branch to
// origin. Whether the commit is signed is git's own setting.
func TestCommitAndPushShowsTheCommit(t *testing.T) {
	t.Parallel()

	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}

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

	w := testkit.NewWorkspace(t, dir, "feature/x")
	b := &bootstrapper{cmd: "thyra bootstrap", o: &setup.Options{NoPush: true}, p: &ui.Prompter{Yes: true}, w: w, g: git.Repo{Dir: dir}}

	// --no-push: a commit here only, which is all Thyra on this machine reads.
	if err := b.commitAndPush("cluster test"); err != nil {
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

	if b.g.Pushed("feature/x") {
		t.Fatal("pushed with --no-push")
	}

	// Flux pulls from origin: with --no-push it waits for a later run...
	if ok, err := b.canPull("Flux"); ok || err != nil {
		t.Fatalf("fluxCanPull with --no-push: %v, %v", ok, err)
	}

	// ...and without, it pushes first.
	b.o.NoPush = false

	if ok, err := b.canPull("Flux"); !ok || err != nil {
		t.Fatalf("fluxCanPull: %v, %v", ok, err)
	}

	head := strings.TrimSpace(run("git", "-C", dir, "rev-parse", "HEAD"))
	if got := strings.TrimSpace(run("git", "--git-dir", remote, "rev-parse", "feature/x")); got != head {
		t.Errorf("remote feature/x is %s, want %s", got, head)
	}

	if !b.g.Pushed("feature/x") {
		t.Error("pushed() after the push")
	}

	// --yes without --no-push pushes the commit it makes. Git set not to sign: unsigned.
	run("git", "-C", dir, "config", "commit.gpgsign", "false")

	if err := os.WriteFile(filepath.Join(dir, "machineconfig/cluster.yaml"), []byte("kind: Cluster\n# more\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := b.commitAndPush("more"); err != nil {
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

	if err := b.commitAndPush("without node-1"); err != nil {
		t.Fatal(err)
	}

	if files := run("git", "-C", dir, "ls-tree", "-r", "--name-only", "HEAD"); files != ".gitignore\n" {
		t.Errorf("left in the commit: %s", files)
	}
}

// The bootstrap folder's files: every document an object, empty and comment-only ones
// skipped, and one without a name refused.
func TestDecodeManifests(t *testing.T) {
	t.Parallel()

	objs, err := decodeManifests([]byte("# a comment\n---\napiVersion: v1\nkind: ServiceAccount\nmetadata:\n  name: a\n  namespace: kube-system\n---\n---\napiVersion: batch/v1\nkind: Job\nmetadata:\n  name: b\n"))
	if err != nil || len(objs) != 2 || objs[1].GetKind() != "Job" || objs[0].GetNamespace() != "kube-system" {
		t.Fatalf("%v, %v", objs, err)
	}

	if _, err := decodeManifests([]byte("apiVersion: v1\nkind: ConfigMap\n")); err == nil {
		t.Error("no name should be an error")
	}
}

// A bootstrap makes two commits, and asks once whether to push: after the last one. With a Flux to
// start, which needs the commit, that comes right before it starts.
func TestPushIsAskedOnce(t *testing.T) {
	t.Parallel()

	for _, withFlux := range []bool{false, true} {
		l := newLab(t, false, 1)
		remote := filepath.Join(t.TempDir(), "origin.git")
		l.git("init", "-q", "--bare", "-b", "main", remote)
		l.git("remote", "add", "origin", remote)

		answers := []string{commitCluster, theKingston, fromTheList, nameLAN, nameCeph, noExtension, noWatchdog, wipe, commitMachines}

		if withFlux {
			if _, err := scaffold.Write(l.dir, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: "machineconfig", FluxPath: "clusters/home"}, flux.New().Part()); err != nil {
				t.Fatal(err)
			}
		}

		if !withFlux {
			answers = append(answers, "y")
		}

		b := l.bootstrapper("thyra bootstrap", answers...)
		if err := l.steps(b, []string{"node-1"}); err != nil {
			t.Fatal(err)
		}

		if got := b.g.Pushed("main"); got == withFlux {
			t.Errorf("Flux %t: pushed after the last commit is %t", withFlux, got)
		}

		if !withFlux {
			continue
		}

		b.p.In = bufio.NewReader(strings.NewReader("y\n"))

		if ok, err := (moduleRun{b: b}).ready("20-flux.yaml"); !ok || err != nil || !b.g.Pushed("main") {
			t.Errorf("before Flux starts: %t, %v", ok, err)
		}

		if ok, err := (moduleRun{b: b}).ready("30-yours.yaml"); !ok || err != nil {
			t.Errorf("a file of your own: %t, %v", ok, err)
		}
	}
}

// Before it asks anything, bootstrap knows if it can commit, and build the ISOs.
func TestCanBootstrap(t *testing.T) {

	dir, bin := t.TempDir(), t.TempDir()
	o := &setup.Options{Folder: dir, Path: "machineconfig"}

	engine := func(script string) {
		t.Helper()

		testkit.WriteScript(t, filepath.Join(bin, "podman"), script)
	}

	t.Setenv("CONTAINER_CLI", filepath.Join(bin, "podman"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.useConfigOnly")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	engine("exit 125")

	if err := canBootstrap(o); err == nil || !strings.Contains(err.Error(), "git doesn't know who you are") {
		t.Fatal(err)
	}

	t.Setenv("GIT_COMMITTER_NAME", "Someone")
	t.Setenv("GIT_COMMITTER_EMAIL", "someone@example.com")

	if err := canBootstrap(o); err == nil || !strings.Contains(err.Error(), "doesn't answer") {
		t.Fatal(err)
	}

	engine("exit 0")

	if err := canBootstrap(o); err != nil {
		t.Fatal(err)
	}
}

func TestUncommitted(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 0)
	g := git.Repo{Dir: l.dir}

	l.git("add", "-A")
	l.git("commit", "-qm", "start")

	if got := g.Uncommitted("machineconfig"); len(got) > 0 {
		t.Fatalf("a clean checkout: %q", got)
	}

	l.edit("machineconfig/common/time.yaml", "apiVersion", "# later\napiVersion")
	l.write("machineconfig/common/new.yaml", "")
	l.write("README.md", "")

	if got, want := g.Uncommitted("machineconfig"), []string{"machineconfig/common/time.yaml", "machineconfig/common/new.yaml"}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}
