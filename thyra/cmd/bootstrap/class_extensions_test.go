package bootstrap

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/workspace"
)

// h5Class is a class with everything that we'd suggest for the lab's machines.
const h5Class = `apiVersion: thyroros.dev/v1alpha1
kind: Class
metadata:
  name: odroid-h5
spec:
  extensions:
    - siderolabs/realtek-firmware
    - siderolabs/intel-ucode
    - siderolabs/i915
`

const h5Extensions = "siderolabs/realtek-firmware siderolabs/intel-ucode siderolabs/i915"

// withClass gives the lab that class, and machines that have no ISO yet.
func (l *lab) withClass() {
	l.t.Helper()

	if err := os.MkdirAll(l.dir+"/machineconfig/classes/odroid-h5", 0o755); err != nil {
		l.t.Fatal(err)
	}

	l.write("machineconfig/classes/odroid-h5/class.yaml", h5Class)

	if err := os.RemoveAll(l.dir + "/.thyra/iso"); err != nil {
		l.t.Fatal(err)
	}

	l.isos = nil
}

func (l *lab) wantClass(name string, classes ...string) {
	l.t.Helper()

	if m := l.machineDoc(name); !slices.Equal(m.Classes, classes) || len(m.OwnExtensions) > 0 {
		l.t.Errorf("%s has the classes %v and the extensions %v of its own", name, m.Classes, m.OwnExtensions)
	}
}

// A new cluster with a class asks for it before the ISOs are built, since some machines can't reach us
// without its extensions. The next machine is most likely of the same type.
func TestBootstrapClass(t *testing.T) {
	l := newLab(t, false, 2)
	l.withClass()

	out := testkit.CaptureUI(t)

	const theOnlyClass, theSameType = "", ""

	if _, err := l.run([]string{"node-1", "node-2"}, theOnlyClass, theSameType, commitCluster,
		theKingston, fromTheList, nameLAN, nameCeph,
		noWatchdog, wipe, commitMachines); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	l.wantInstalled()
	l.wantClass("node-1", "odroid-h5")
	l.wantClass("node-2", "odroid-h5")

	if want := []string{"node-1 with " + h5Extensions, "node-2 with " + h5Extensions}; !slices.Equal(l.isos, want) {
		t.Errorf("we built %q, want %q", l.isos, want)
	}

	if s := out.String(); !strings.Contains(s, "2. odroid-h5  machineconfig/classes/odroid-h5/, with realtek-firmware, intel-ucode, i915\n") {
		t.Errorf("it doesn't say what the class has:\n%s", s)
	}
}

// The class is known from --class too, also if the machines share their ISO.
func TestBootstrapClassFlag(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 0)
	l.withClass()
	l.switchOn(l.machine(workspace.SharedToken, uuid1, "192.0.2.101"))

	if err := os.RemoveAll(l.dir + "/.thyra/iso"); err != nil {
		t.Fatal(err)
	}

	b := l.bootstrapper("thyra bootstrap", commitCluster, theKingston, fromTheList, nameLAN, nameCeph, noWatchdog, wipe, commitMachines)
	b.o.Classes, b.o.SharedISO = []string{"odroid-h5"}, true

	if err := l.steps(b, []string{"node-1"}); err != nil {
		t.Fatal(err)
	}

	l.wantClass("node-1", "odroid-h5")

	if want := []string{"shared with siderolabs/i915 siderolabs/intel-ucode siderolabs/realtek-firmware"}; !slices.Equal(l.isos, want) {
		t.Errorf("we built %q, want %q", l.isos, want)
	}

	// The ISO still fits when a machine of no class shares it.
	if classes, err := b.isoClasses(workspace.SharedToken, "amd64"); err != nil || !slices.Contains(classes, "odroid-h5") {
		t.Errorf("the next one would have the classes %v: %v", classes, err)
	}
}

// A machine that joins a cluster is asked about once, before its ISO is built if that makes a difference.
func TestNodeAddClassExtensions(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 1, 1)
	l.switchOn(l.machine("node-2", uuid2, "192.0.2.102"))
	l.withClass()
	l.git("add", ".")
	l.git("commit", "-qm", "a class")

	if err := l.add([]string{"node-2"}, anyWorker, "odroid-h5", wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	l.wantClass("node-2", "odroid-h5")

	// One that's different is still asked about the rest later.
	l.switchOn(l.other("node-3", uuid3, "192.0.2.103"))

	if err := os.RemoveAll(l.dir + "/.thyra/iso"); err != nil {
		t.Fatal(err)
	}

	if err := l.add([]string{"node-3"}, anyWorker, ownSettings,
		theSamsung, noVolume, withoutLimits, fromTheList, nameLAN, nameCeph, "gpu",
		"y", wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	// What its hardware wants is for the next one like it as well.
	l.wantClass("node-3", "gpu")

	if got := l.git("show", "HEAD:machineconfig/classes/gpu/class.yaml"); !strings.Contains(got, "\n  name: gpu\n\nspec:\n  extensions:\n    - siderolabs/intel-ucode\n") {
		t.Errorf("its class is\n%s", got)
	}

	if want := []string{"node-2 with " + h5Extensions, "node-3 with "}; !slices.Equal(l.isos, want) {
		t.Errorf("we built %q, want %q", l.isos, want)
	}

	// Installed again, it has them from the start.
	b := l.bootstrapper("thyra node replace")
	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	m, _ := b.inv.Machine("node-2")
	if err := b.returns(m); err != nil {
		t.Fatal(err)
	}

	if classes, err := b.isoClasses("node-2", "amd64"); err != nil || !slices.Equal(classes, []string{"odroid-h5"}) {
		t.Errorf("its next ISO is for %v: %v", classes, err)
	}
}
