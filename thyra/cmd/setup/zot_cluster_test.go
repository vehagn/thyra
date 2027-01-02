package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/zot"
)

// zot has a folder of its own that Flux applies, and a new address ends up in there.
func TestZotForFlux(t *testing.T) {
	t.Parallel()

	w := testkit.NewWorkspace(t, t.TempDir(), "main")

	const synced = "flux/clusters/home"

	for _, address := range []string{"192.0.2.50", "192.0.2.51"} {
		if _, err := writeZotForFlux(w, synced, zot.InCluster{Address: address}); err != nil {
			t.Fatal(err)
		}

		release, err := os.ReadFile(filepath.Join(w.Root, "flux/infrastructure/storage/zot/helm-release.yaml"))
		if err != nil || !strings.Contains(string(release), "lbipam.cilium.io/ips: "+address+"\n") {
			t.Errorf("no %s in the HelmRelease (%v):\n%s", address, err, release)
		}
	}

	ks, err := os.ReadFile(filepath.Join(w.Root, "flux/infrastructure/storage/zot/flux-ks.yaml"))
	if err != nil || !strings.Contains(string(ks), "path: ./flux/infrastructure/storage/zot\n") {
		t.Errorf("Flux looks elsewhere (%v):\n%s", err, ks)
	}

	var lists string

	for _, f := range scaffold.FluxLists(synced) {
		data, _ := os.ReadFile(filepath.Join(w.Root, f))
		lists += string(data)
	}

	if strings.Count(lists, "infrastructure/storage/zot/flux-ks.yaml") != 1 {
		t.Errorf("Flux's list doesn't have zot once:\n%s", lists)
	}
}
