package bootstrap

import (
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/internal/testkit"
)

// Bootstrap says of each machine that stopped why, and what to do, once each time it stops.
func TestSayStopped(t *testing.T) {
	l := newCluster(t, false, 1, 1)

	b := l.bootstrapper("thyra bootstrap")
	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	out := testkit.CaptureUI(t)

	const (
		old   = "The machine at 192.0.2.109 stopped, since there's an old install on one of its disks"
		order = "node-1 started from its boot medium instead of the disk it's installed on"
	)

	l.store.MarkStopped("192.0.2.109")
	b.pending()

	if out.Len() > 0 {
		t.Errorf("it may still ask what to do, but we said\n%s", out)
	}

	later := func() { l.now = l.now.Add(stoppedFor) }
	later()

	for i, step := range []struct {
		do         func()
		old, order int
	}{
		{func() {}, 1, 0},
		{func() {}, 1, 0},
		{func() { l.store.MarkStopped(l.machines[0].address); later() }, 1, 1},
		{func() { l.now = l.now.Add(time.Minute); l.store.MarkStopped("192.0.2.109"); later() }, 2, 1},
		{func() { l.store.UnmarkStopped("192.0.2.109") }, 2, 1},
	} {
		step.do()

		b.pending()

		if o, r := strings.Count(out.String(), old), strings.Count(out.String(), order); o != step.old || r != step.order {
			t.Errorf("step %d: said %d and %d times, want %d and %d:\n%s", i, o, r, step.old, step.order, out)
		}

		// It could be one of the cluster's at an address that Thyra doesn't know it by.
		if n := strings.Count(out.String(), "If it's one of the cluster's machines, take the medium out"); n != step.old {
			t.Errorf("step %d: said %d times not to wipe one of the cluster's, want %d:\n%s", i, n, step.old, out)
		}
	}
}
