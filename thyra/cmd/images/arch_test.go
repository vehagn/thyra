package images

import (
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

func writeFile(t *testing.T, file, data string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// imageFor is an image of random bytes for an architecture.
func imageFor(t *testing.T, arch string) v1.Image {
	t.Helper()

	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}

	c, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}

	c = c.DeepCopy()
	c.OS, c.Architecture = "linux", arch

	if img, err = mutate.ConfigFile(img, c); err != nil {
		t.Fatal(err)
	}

	return img
}

// The machines share one installer. With the first arm64 machine, it's built for that as well, and what it
// has for the others stays as it is.
func TestInstallerForEachArch(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()

	w := testRepo(t)
	ctx := t.Context()
	installer := strings.TrimPrefix(srv.URL, "http://") + "/installer"

	// An imager that has an image ready for each architecture, and notes what it built.
	dir := t.TempDir()
	built := filepath.Join(dir, "built")
	binary := filepath.Join(dir, "imager")
	testkit.WriteScript(t, binary, `echo "$3" >> `+built+`
for out; do :; done
cp "`+dir+`/installer-$3.tar" "$out/"`)

	for _, arch := range []string{"amd64", "arm64"} {
		if err := crane.Save(imageFor(t, arch), "installer", filepath.Join(dir, "installer-"+arch+".tar")); err != nil {
			t.Fatal(err)
		}
	}

	ensure := func(ms ...testdocs.M) (string, error) {
		t.Helper()
		writeFile(t, filepath.Join(w.Root, testdocs.ClusterPath), testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0", "installer: "+installer))
		writeFile(t, filepath.Join(w.Root, testdocs.MachinesPath), testdocs.Machines(ms...))

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			t.Fatal(err)
		}

		targets, err := InstallerTargets(inv)
		if err != nil {
			t.Fatal(err)
		}

		return targets[0].ref, EnsureInstallers(ctx, w, inv, InstallerOptions{imager: binary})
	}

	want := func(ref string, runs string, arches ...string) {
		t.Helper()

		if got, err := imager.Architectures(ctx, ref); err != nil || !slices.Equal(got, arches) {
			t.Errorf("the installer is for %v, %v, want %v", got, err, arches)
		}

		data, err := os.ReadFile(built)
		if err != nil {
			t.Fatal(err)
		}

		if got := strings.Join(strings.Fields(string(data)), " "); got != runs {
			t.Errorf("we've built %q, want %q", got, runs)
		}

		if ok, err := signedHere(ctx, w, ref); err != nil || !ok {
			t.Errorf("it's signed: %t, %v", ok, err)
		}
	}

	arm := testdocs.Node2
	arm.Arch = "arm64"

	ref, err := ensure(testdocs.Node1)
	if err != nil {
		t.Fatal(err)
	}

	want(ref, "amd64", "amd64")

	for range 2 { // there's nothing to build the second time
		if _, err := ensure(testdocs.Node1, arm); err != nil {
			t.Fatal(err)
		}

		want(ref, "amd64 arm64", "amd64", "arm64")
	}

	// We don't put our name to what somebody else has pushed.
	if err := crane.Push(imageFor(t, "amd64"), ref); err != nil {
		t.Fatal(err)
	}

	if _, err := ensure(testdocs.Node1, arm); err == nil || !strings.Contains(err.Error(), "isn't for arm64 yet, and we can't add that") {
		t.Errorf("with somebody else's installer: %v", err)
	}
}

func TestMissingArch(t *testing.T) {
	for want, c := range map[string]InstallerCheck{
		"doesn't exist":       {Arches: []string{"amd64", "arm64"}, Missing: []string{"amd64", "arm64"}},
		"isn't for arm64 yet": {Arches: []string{"amd64", "arm64"}, Missing: []string{"arm64"}},
	} {
		if got := c.Lacks(); got != want {
			t.Errorf("it %s, want %s", got, want)
		}
	}
}

func TestISOName(t *testing.T) {
	for _, c := range []struct{ name, arch, want string }{
		{"node-1", "amd64", "node-1"},
		{"node-1", "arm64", "node-1"}, // it has no other ISO
		{workspace.SharedToken, "amd64", "shared"},
		{workspace.SharedToken, "arm64", "shared-arm64"},
	} {
		if got := ISOName(c.name, c.arch); got != c.want {
			t.Errorf("the ISO of %s for %s is %s, want %s", c.name, c.arch, got, c.want)
		}
	}
}

// A machine's ISO is for the architecture that git says, and a new one's for the cluster's.
func TestMachineArch(t *testing.T) {
	w := testRepo(t)
	m := testdocs.Node2
	m.Arch = "arm64"
	writeFile(t, filepath.Join(w.Root, testdocs.MachinesPath), testdocs.Machines(m))

	left := testdocs.Node1
	left.Name, left.Arch = "node-3", "arm64"

	if err := workspace.WritePrivate(w.File(workspace.WaitingDir, left.Name, workspace.PreviousFile), []byte(testdocs.Machines(left))); err != nil {
		t.Fatal(err)
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{"node-2": "arm64", "node-3": "arm64", "node-4": "amd64"} {
		if got := machineArch(w, inv, name); got != want {
			t.Errorf("%s is %s, want %s", name, got, want)
		}
	}
}

// An architecture that we know the distribution has images for isn't asked about.
func TestCheckArch(t *testing.T) {
	if err := CheckArch(t.Context(), &v1alpha1.OSSpec{Version: "v1.15.0", Arch: "arm64"}); err != nil {
		t.Error(err)
	}
}
