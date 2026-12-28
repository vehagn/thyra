package images

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/bootmedium"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// testRepo is a new cluster's repository.
func testRepo(t *testing.T) *workspace.Workspace {
	t.Helper()

	bundle, err := testkit.Secrets()
	if err != nil {
		t.Fatal(err)
	}

	return testkit.ClusterRepo(t, bundle, "https://192.0.2.10:6443")
}

// An ISO has its machine report to Thyra. One from before that is still current, as it may be
// on a boot medium.
func TestISOReports(t *testing.T) {
	w := testRepo(t)

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	// The imager, which puts what it is asked for in the ISO. We first ask the engine if it runs.
	engine := filepath.Join(t.TempDir(), "engine")
	testkit.WriteScript(t, engine, `case $1 in
info | rm) ;;
create) echo 123 ;;
cp) printf '\050\265\057\375%s' "$2" > "$3" ;;
*)
  printf '%s\n' "$@" > "${5%:/out}/metal-amd64.iso"
  for a; do case $a in *:/usr/install/*:ro) cp "${a%%:*}" "$INITRAMFS" ;; esac; done
  ;;
esac`)

	initramfs := filepath.Join(t.TempDir(), "initramfs")
	t.Setenv("INITRAMFS", initramfs)

	t.Setenv("CONTAINER_CLI", engine)

	ctx, spec, dir := context.Background(), &inv.Spec, w.ClusterDir()

	iso, err := BuildISO(ctx, w, spec, dir, "node-1", "")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.events.sink=192.0.2.5:8443\n") {
		t.Errorf("the ISO doesn't have the machine report to Thyra:\n%s", data)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.hostname=node-1-boot-iso\n") {
		t.Errorf("the ISO doesn't say which machine it's for:\n%s", data)
	}

	if bootmedium.Ready("amd64") == nil { // else we've only warned
		data, _ := os.ReadFile(iso)
		if !strings.Contains(string(data), "\n--extra-kernel-arg\n"+bootmedium.KernelArg+"\n") {
			t.Errorf("the ISO doesn't have the machine ask what to do once it's installed:\n%s", data)
		}

		// Talos's own comes first, since the imager looks there for its kernel modules. Ours has the token.
		token, err := w.NodeToken("node-1")
		if err != nil {
			t.Fatal(err)
		}

		data, _ = os.ReadFile(initramfs)

		ours, ok := bytes.CutPrefix(data, []byte("\x28\xb5\x2f\xfd123:/usr/install/amd64/initramfs.xz"))

		z, err := zstd.NewReader(bytes.NewReader(ours))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()

		if archive, err := io.ReadAll(z); !ok || err != nil || !bytes.HasPrefix(archive, []byte("070701")) || !bytes.Contains(archive, []byte(token)) {
			t.Errorf("the ISO has another initramfs, of %d bytes: %v", len(data), err)
		}

		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(iso), "*initramfs*")); len(left) > 0 {
			t.Errorf("it left %s behind", left)
		}
	}

	before, err := isoBuild(ctx, w, spec, dir, "node-1")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso + ".inputs"); strings.TrimSpace(string(data)) != isoInputs(w, before) {
		t.Error("the fingerprint has what the ISO reports to in it: ISOs from before are built again")
	}

	if current, err := ISOCurrent(ctx, w, spec, dir, "node-1", iso); err != nil || !current {
		t.Errorf("a new ISO is current: %v, %v", current, err)
	}
}

func TestMediumHostname(t *testing.T) {
	long := strings.Repeat("a", 53)

	for name, want := range map[string]string{
		"node-1":              "node-1-boot-iso",
		workspace.SharedToken: "thyra-boot-iso",
		long + "-and-more":    long + "-boot-iso", // up to 63, and no two dashes in a row
	} {
		if got := mediumHostname(name); got != want || len(got) > 63 {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

// A machine waits as long as its Machine says, else as long as the Cluster does.
func TestWaitForThyra(t *testing.T) {
	w := testRepo(t)
	dir, spec := w.ClusterDir(), &v1alpha1.ClusterSpec{}

	check := func(when, want string) {
		t.Helper()

		got := ""
		if d, err := waitForThyra(w, spec, dir, "node-1"); err != nil {
			t.Fatal(err)
		} else if d != nil {
			got = time.Duration(*d).String()
		}

		if got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}

	check("nobody says", "")

	minutes := v1alpha1.Duration(3 * time.Minute)
	spec.Enrolment.WaitForThyra = &minutes

	check("the Cluster says", "3m0s")

	file := filepath.Join(dir, render.MachinesFolder, "node-1.yaml")

	data := testdocs.Machines(testdocs.M{Name: "node-1", Role: "controlplane", UUID: "00000000-0000-0000-0000-000000000001"})
	if err := os.WriteFile(file, []byte(strings.Replace(data, "spec:\n", "spec:\n  waitForThyra: 0\n", 1)), 0o644); err != nil {
		t.Fatal(err)
	}

	check("the Machine says", "0s")
}

// A new token replaces the old one's hash in git, so that an ISO that got lost is of no use.
func TestNewToken(t *testing.T) {
	w := testRepo(t)
	testkit.CaptureUI(t)

	hash := func(name string) string {
		t.Helper()

		token, err := w.NodeToken(name)
		if err != nil {
			t.Fatal(err)
		}

		return workspace.SHA256(token)
	}

	gone := strings.Repeat("ab", 32)
	own, shared := hash("node-1"), hash(workspace.SharedToken)
	uuid := func(n string) string { return "00000000-0000-0000-0000-00000000000" + n }

	file := func(name string) string { return clusterdir.MachineFile(w.ClusterDir(), name) }
	if err := os.MkdirAll(filepath.Dir(file("node-1")), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(w.Root, testdocs.ClusterPath), []byte(testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0")), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, m := range []testdocs.M{
		{Name: "node-1", Role: "controlplane", UUID: uuid("1"), TokenSHA256: own},
		{Name: "node-2", Role: "worker", UUID: uuid("2"), TokenSHA256: shared},
		{Name: "node-3", Role: "worker", UUID: uuid("3"), TokenSHA256: shared},
		{Name: "node-4", Role: "worker", UUID: uuid("4"), TokenSHA256: gone},
	} {
		if err := os.WriteFile(file(m.Name), []byte("# mine\n"+testdocs.Machines(m)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	renew := func(name string) error {
		t.Helper()

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			t.Fatal(err)
		}

		return newToken(w, inv, name)
	}

	has := func(name, want string) {
		t.Helper()

		if data, _ := os.ReadFile(file(name)); !strings.Contains(string(data), "tokenSha256: "+want+"\n") || !strings.HasPrefix(string(data), "# mine\n") {
			t.Errorf("want the hash %s in\n%s", want, data)
		}
	}

	// node-4's token isn't in .thyra any more, and node-5 isn't in git yet.
	for _, name := range []string{"node-1", "node-4", "node-5"} {
		if err := renew(name); err != nil {
			t.Fatal(err)
		}
	}

	if hash("node-1") == own {
		t.Error("node-1 has the old token")
	}

	has("node-1", hash("node-1"))
	has("node-4", hash("node-4"))
	has("node-2", shared)

	if err := renew("node-2"); err == nil || !strings.Contains(err.Error(), "thyra node iso shared --new-token") {
		t.Errorf("one of a shared ISO: %v", err)
	}

	if err := renew(workspace.SharedToken); err != nil {
		t.Fatal(err)
	}

	has("node-2", hash(workspace.SharedToken))
	has("node-3", hash(workspace.SharedToken))

	if hash(workspace.SharedToken) == shared {
		t.Error("the shared ISO has the old token")
	}
}

// An ISO's fingerprint changes with what the machine reads from it: URL, token, CA.
func TestISOInputs(t *testing.T) {
	t.Parallel()

	w := &workspace.Workspace{Root: t.TempDir(), Context: &v1alpha1.Context{}}
	b := &imager.Build{Distribution: "heimdallos", TalosVersion: "v1.15.0-heimdall.3", Arch: "amd64", Kind: imager.SecureBootISO,
		Args: []string{"--extra-kernel-arg", "talos.config=https://10.144.12.11:8443/v1/config?token=x"}}

	before := isoInputs(w, b)
	if isoInputs(w, b) != before {
		t.Fatal("not stable")
	}

	b.Args[1] = "talos.config=https://192.168.1.50:8443/v1/config?token=x"
	if isoInputs(w, b) == before {
		t.Error("a new URL kept the fingerprint")
	}
}
