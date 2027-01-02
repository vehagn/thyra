package bootstrap

import (
	"cmp"
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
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

// Nothing is wiped if the machine couldn't get its config or its installer afterwards.
func TestNoWipeWithoutUs(t *testing.T) {
	t.Parallel()

	l := newCluster(t, false, 2, 1)
	stays := func(why string, err error) {
		t.Helper()

		if err == nil || !strings.Contains(err.Error(), why) {
			t.Errorf("we said %v, want %q", err, why)
		}

		if m := l.machines[1]; m.reset != nil || m.off {
			t.Fatalf("node-2 was reset: %+v", m.reset)
		}

		l.wantNodes([]string{"node-1", "node-2"}, []string{"node-1"})
	}

	l.unreached = errors.New("the machines can't reach Thyra")
	stays("stopped before anything was installed or wiped", l.replace("node-2", "n"))

	l.unreached = nil
	l.edit("cluster.yaml", `installer: ""`, "installer: 127.0.0.1:1/talos/installer")
	l.git("commit", "-qam", "an installer of our own")
	stays("can't reach 127.0.0.1:1, which the machines install from (connection refused)", l.replace("node-2"))
}

// We ask Thyra something the way the machines do, so we notice an address that leads elsewhere, and a
// certificate that they don't trust.
func TestReachThyra(t *testing.T) {
	t.Parallel()

	for name, c := range map[string]struct {
		url, certFor, want string // without a url, it's the address that Thyra listens on
	}{
		"here":                {"", "127.0.0.1", ""},
		"elsewhere":           {"https://127.0.0.1:1", "127.0.0.1", "(connection refused). Make sure that the address leads to this computer"},
		"another certificate": {"", "192.0.2.5", "make another certificate with thyra ca 127.0.0.1"},
	} {
		t.Run(name, func(t *testing.T) {
			w := testkit.NewWorkspace(t, t.TempDir(), "main")

			if err := keys.PrivateCA(w.File(workspace.CADir), keys.ECDSAP256, c.certFor); err != nil {
				t.Fatal(err)
			}

			reach := func() error {
				here := freeAddress(t)
				w.Context.Spec.Thyra.Listen = here

				b := newBootstrapper(w, &ui.Prompter{}, nil, "thyra node add")
				b.inv = &render.Inventory{Spec: v1alpha1.ClusterSpec{Enrolment: v1alpha1.EnrolmentSpec{URL: cmp.Or(c.url, "https://"+here)}}}

				return b.reachThyra(t.Context())
			}

			// Another test may take the address before Thyra does.
			err := reach()
			for range 20 {
				if !errors.Is(err, syscall.EADDRINUSE) {
					break
				}

				err = reach()
			}

			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Errorf("we said %v, want %q", err, c.want)
			}
		})
	}
}

// freeAddress is an address on this machine that nothing listens on, for now.
func freeAddress(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	return l.Addr().String()
}
