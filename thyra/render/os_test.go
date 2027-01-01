package render

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

// What the machines run was spec.talos until Thyra 0.4, and a cluster.yaml that says so works as before.
func TestOldNameOfOS(t *testing.T) {
	doc := testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0", "installer: zot.example/talos/installer")
	old := strings.Replace(doc, "\n  os:\n", "\n  talos:\n", 1)

	load := func(doc string) (*Inventory, string, error) {
		t.Helper()

		dir := t.TempDir()
		write(t, dir, "cluster.yaml", doc)

		if err := os.Mkdir(filepath.Join(dir, "machineconfig"), 0o755); err != nil {
			t.Fatal(err)
		}

		inv, err := LoadInventory(filepath.Join(dir, "machineconfig"))

		return inv, OSKey(filepath.Join(dir, "cluster.yaml")), err
	}

	want, key, err := load(doc)
	if err != nil || key != "os" || want.Spec.OS.Version != "v1.15.0" {
		t.Fatalf("%+v, %s: %v", want, key, err)
	}

	got, key, err := load(old)
	if err != nil || key != "talos" || !reflect.DeepEqual(got, want) {
		t.Errorf("with the old name, %+v, %s, want %+v: %v", got, key, want, err)
	}

	if _, _, err := load(doc + "  talos:\n    version: v1.14.7\n"); err == nil || !strings.Contains(err.Error(), "both spec.os and spec.talos") {
		t.Errorf("with both: %v", err)
	}
}
