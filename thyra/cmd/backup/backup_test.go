package backup

import (
	"archive/tar"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/workspace"
)

const testPassphrase = "correct horse battery"

// A cluster's keys go into a backup, and come back in a clone of its repository. What we can make
// again stays out.
func TestBackupAndRestore(t *testing.T) {
	testkit.CaptureUI(t)

	backupWork = 10

	home, repo, clone := t.TempDir(), filepath.Join(t.TempDir(), "cluster"), filepath.Join(t.TempDir(), "clone")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	if err := testkit.Run(setup.CmdInit, repo, "--yes", "--thyra-url", "https://192.0.2.5:8443"); err != nil {
		t.Fatal(err)
	}

	g := git.Repo{Dir: repo}
	for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "-m", "a cluster"}, {"clone", "-q", repo, clone}} {
		if _, err := g.Run(args...); err != nil {
			t.Fatal(err)
		}
	}

	dir := filepath.Join(repo, workspace.DirName)
	for _, name := range []string{"iso/node-1.iso", "zot/data/blob", "snapshots/old.snapshot", "kubeconfig", "state/thyra.log"} {
		if err := workspace.WritePrivate(filepath.Join(dir, name), []byte("left out")); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Chmod(filepath.Join(dir, workspace.CADir, keys.CAKey), 0o640); err != nil {
		t.Fatal(err)
	}

	// The machines get the logins of both files, and the cluster's own wins.
	login := func(host, user string) string {
		return "---\napiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: " + host + "\nusername: " + user + "\npassword: secret\n"
	}

	for file, data := range map[string]string{
		filepath.Join(dir, workspace.RegistryAuth): login("ghcr.io", "ours"),
		registry.UserLogins():                      login("ghcr.io", "mine") + login("docker.io", "mine"),
	} {
		if err := workspace.WritePrivate(file, []byte(data)); err != nil {
			t.Fatal(err)
		}
	}

	t.Chdir(repo)
	testkit.GiveStdin(t, "short\n")

	if err := testkit.Run(CmdBackup); err == nil || !strings.Contains(err.Error(), "at least 12 characters") {
		t.Fatalf("a short passphrase: %v", err)
	}

	testkit.GiveStdin(t, testPassphrase+"\n")

	for _, in := range []string{".", "machineconfig", "keys.age"} {
		if err := testkit.Run(CmdBackup, in); err == nil || !strings.Contains(err.Error(), "inside the cluster's repository") {
			t.Fatalf("a backup in %s: %v", in, err)
		}
	}

	if err := testkit.Run(CmdBackup); err != nil {
		t.Fatal(err)
	}

	made, _ := filepath.Glob(filepath.Join(home, "*"))
	if len(made) != 1 || !strings.HasPrefix(filepath.Base(made[0]), "thyra-cluster-2") {
		t.Fatalf("made %v", made)
	}

	if st, err := os.Stat(made[0]); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("others can read it: %v %v", st.Mode(), err)
	}

	want := testkit.FilesIn(t, dir)
	for name, text := range want {
		if text == "left out" {
			delete(want, name)
		}
	}

	want[workspace.RegistryAuth] = login("ghcr.io", "ours") + login("docker.io", "mine")

	if len(want) < 6 {
		t.Fatalf("only %v", slices.Sorted(maps.Keys(want)))
	}

	// Somewhere else, with the wrong passphrase, and then with the right one.
	t.Chdir(t.TempDir())
	testkit.GiveStdin(t, testPassphrase+"\n")

	if err := testkit.Run(CmdRestore, made[0]); err == nil || !strings.Contains(err.Error(), "isn't a git repository") {
		t.Fatalf("outside a repository: %v", err)
	}

	t.Chdir(clone)
	testkit.GiveStdin(t, "not the passphrase\n")

	if err := testkit.Run(CmdRestore, made[0]); err == nil || !strings.Contains(err.Error(), "wrong passphrase") {
		t.Fatalf("the wrong passphrase: %v", err)
	}

	testkit.GiveStdin(t, testPassphrase+"\n")

	if err := testkit.Run(CmdRestore, made[0]); err != nil {
		t.Fatal(err)
	}

	got := testkit.FilesIn(t, filepath.Join(clone, workspace.DirName))
	if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
		t.Fatalf("restored %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}

	for name := range want {
		if got[name] != want[name] {
			t.Errorf("%s came back different", name)
		}
	}

	if st, err := os.Stat(filepath.Join(clone, workspace.DirName, workspace.CADir, keys.CAKey)); err != nil || st.Mode().Perm() != 0o640 {
		t.Errorf("ca.key: %v %v", st.Mode(), err)
	}

	if st, err := os.Stat(filepath.Join(clone, workspace.DirName)); err != nil || st.Mode().Perm() != 0o700 {
		t.Errorf(".thyra: %v %v", st.Mode(), err)
	}

	// What is there already is never replaced.
	testkit.GiveStdin(t, testPassphrase+"\n")

	t.Chdir(filepath.Join(clone, "machineconfig"))

	if err := testkit.Run(CmdRestore, made[0]); err == nil || !strings.Contains(err.Error(), "\nmv ../.thyra ~/thyra-cluster-before\n") {
		t.Fatalf("over keys that are there: %v", err)
	}
}

// A backup that was cut short or changed doesn't open.
func TestBrokenBackup(t *testing.T) {
	backupWork = 10

	dir, file := t.TempDir(), filepath.Join(t.TempDir(), "backup.age")
	if err := os.WriteFile(filepath.Join(dir, "key"), []byte(strings.Repeat("secret", 40000)), 0o600); err != nil {
		t.Fatal(err)
	}

	snapshot := filepath.Join(t.TempDir(), "snapshot")
	if err := os.WriteFile(snapshot, []byte("etcd"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := writeBackup(file, dir, map[string]string{"snapshots/etcd.snapshot": snapshot}, testPassphrase); err != nil {
		t.Fatal(err)
	}

	read := func() (names []string, err error) {
		err = readBackup(file, testPassphrase, func(h *tar.Header, _ io.Reader) error { names = append(names, h.Name); return nil })

		return names, err
	}

	if names, err := read(); err != nil || !slices.Equal(names, []string{"key", "snapshots/etcd.snapshot"}) {
		t.Fatalf("%v %v", names, err)
	}

	whole, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if strings.Contains(string(whole), "secret") {
		t.Fatal("it isn't encrypted")
	}

	changed := slices.Clone(whole)
	changed[len(changed)-20] ^= 1

	for name, data := range map[string][]byte{"cut short": whole[:len(whole)-10], "changed": changed, "empty": nil, "something else": []byte("hello")} {
		if err := os.WriteFile(file, data, 0o600); err != nil {
			t.Fatal(err)
		}

		if _, err := read(); err == nil {
			t.Errorf("it opens, though it's %s", name)
		}
	}
}

// Neither thyra init nor thyra restore writes keys through a link that a clone came with.
func TestKeysNotThroughLink(t *testing.T) {
	testkit.CaptureUI(t)
	t.Setenv("HOME", t.TempDir())

	r := gittest.New(t, "sha256")
	r.Commit("a trap", map[string]string{".gitignore": ".thyra\n", "shared/readme": "for all\n"})

	if err := os.Symlink("shared", filepath.Join(r.Dir, workspace.DirName)); err != nil {
		t.Fatal(err)
	}

	if err := testkit.Run(setup.CmdInit, r.Dir, "--yes", "--thyra-url", "https://192.0.2.5:8443"); err == nil || !strings.Contains(err.Error(), "has to be a folder") {
		t.Errorf("init: %v", err)
	}

	t.Chdir(r.Dir)

	backup := filepath.Join(t.TempDir(), "backup.age")
	if err := os.WriteFile(backup, []byte("age"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := testkit.Run(CmdRestore, backup); err == nil || !strings.Contains(err.Error(), "has to be a folder") {
		t.Errorf("restore: %v", err)
	}

	if files := testkit.FilesIn(t, filepath.Join(r.Dir, "shared")); len(files) != 1 {
		t.Errorf("shared/ has %v", slices.Sorted(maps.Keys(files)))
	}
}
