package bootstrap

import (
	"strings"
	"testing"
)

// A static address that Thyra doesn't reach the machine at is asked for again: the machine
// tried it, and went back. The next run finds the machine at the one that it kept.
func TestStaticAddressIsTried(t *testing.T) {
	t.Parallel()

	l := newLab(t, true, 1)

	_, err := l.run([]string{"node-1"}, commitCluster, theKingston, fromTheList, nameLAN, nameCeph,
		"198.51.100.11/24", "", "",
		"192.0.2.11/24", "", "",
		noExtension, noWatchdog, "n")
	if err == nil || !strings.Contains(err.Error(), "No disk has been touched") {
		t.Fatalf("err %v", err)
	}

	if m := l.machines[0]; m.address != "192.0.2.11" {
		t.Errorf("it waits at %s", m.address)
	}

	const goOn, theSame = "y", ""

	b, err := l.run(nil, goOn, commitCluster, theSame, "", "", noExtension, noWatchdog, wipe, commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()

	if m, _ := b.inv.Machine("node-1"); m.Address != "192.0.2.11" {
		t.Errorf("its Machine has %s", m.Address)
	}
}
