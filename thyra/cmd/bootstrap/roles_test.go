package bootstrap

import (
	"bufio"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
)

// bootstrapperWith is a bootstrapper for a cluster with these machines (name → role), whose
// questions get answers.
func bootstrapperWith(machines map[string]string, answers string) *bootstrapper {
	b := &bootstrapper{o: &options{}, inv: &render.Inventory{},
		p: &ui.Prompter{In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true}}

	for _, n := range slices.Sorted(maps.Keys(machines)) {
		b.inv.Machines = append(b.inv.Machines, render.Machine{Name: n, Role: machines[n]})
	}

	return b
}

const (
	cp     = v1alpha1.RoleControlPlane
	worker = v1alpha1.RoleWorker
)

// Without --nodes, a new cluster has one machine, and one with machines gets none: Enter
// must never wait for a node-1 that isn't there. A count goes on past the names taken.
func TestNodeNames(t *testing.T) {
	t.Parallel()

	for _, c := range []struct {
		machines map[string]string
		flag     string
		answers  string
		want     string
	}{
		{nil, "", "\n", "node-1"},
		{nil, "", "0\n3\n", "node-1,node-2,node-3"},
		{nil, "", "a, b\n", "a,b"},
		{map[string]string{"hilbert": cp}, "", "\n", ""},
		{map[string]string{"hilbert": cp}, "", "hilbert\ngermain\n", "germain"},
		{map[string]string{"node-1": cp, "node-3": worker}, "", "2\n", "node-2,node-4"},
		{map[string]string{"node-1": cp}, "2", "", "node-1,node-2"}, // --nodes 2: two in all
	} {
		b := bootstrapperWith(c.machines, c.answers)
		b.o.Nodes = c.flag

		got, err := b.nodeNames()
		if err != nil || strings.Join(got, ",") != c.want {
			t.Errorf("%v, --nodes %q, answers %q: %v, %v; want %s", c.machines, c.flag, c.answers, got, err, c.want)
		}
	}

	b := bootstrapperWith(map[string]string{"hilbert": cp}, "")
	b.p = &ui.Prompter{Yes: true}

	if got, err := b.nodeNames(); err != nil || len(got) != 0 {
		t.Errorf("--yes with a machine in git: %v, %v", got, err)
	}

	if _, err := parseNodes("a,a", nil); err == nil {
		t.Error("a name twice")
	}
}

func TestNewControlPlaneNodes(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ have, machines, adding, want, out int }{
		{0, 0, 1, 0, 1}, // one machine: a control plane node
		{0, 0, 2, 0, 1}, // two: one control plane node and a worker, never two
		{0, 0, 3, 0, 3}, // three: all control plane nodes
		{0, 0, 5, 0, 3}, // five: three, and two workers
		{1, 1, 1, 0, 0}, // a second machine: a worker
		{1, 2, 1, 0, 0}, // a third, after one and a worker: a third would make two control plane nodes
		{1, 2, 2, 0, 2}, // two more: then three
		{3, 3, 2, 0, 0}, // three already
		{0, 0, 2, 2, 2}, // --controlplane-nodes 2 is yours to ask for
	} {
		if got := newControlPlaneNodes(c.have, c.machines, c.adding, c.want); got != c.out {
			t.Errorf("%+v: %d", c, got)
		}
	}
}

// The roles are settled, and asked where there is a choice, before anything is built.
func TestSettleRoles(t *testing.T) {
	for _, c := range []struct {
		name     string
		machines map[string]string
		add      string
		flag     int
		answers  string // empty: nothing may be asked
		want     map[string]string
		says     string
	}{
		{"one machine", nil, "a", 0, "", map[string]string{"a": cp}, "a will be a control plane node"},
		{"three", nil, "a,b,c", 0, "\n", map[string]string{"a": cp, "b": cp, "c": cp}, "a, b, c will be control plane nodes"},
		{"three, one control plane node", nil, "a,b,c", 0, "1\n", map[string]string{"a": cp, "b": worker, "c": worker}, "b, c will be workers"},
		{"a second one", map[string]string{"a": cp}, "b", 0, "\n", map[string]string{"b": worker}, "b will be a worker"},
		{"a second of three to come", map[string]string{"a": cp}, "b", 0, "2\n3\n", map[string]string{"b": cp}, "add a third soon"},
		{"the third", map[string]string{"a": cp, "b": cp}, "c", 0, "\n", map[string]string{"c": cp}, "c will be a control plane node"},
		{"enough already", map[string]string{"a": cp, "b": cp, "c": cp}, "d", 0, "", map[string]string{"d": worker}, "d will be a worker"},
		{"two by flag", nil, "a,b", 2, "", map[string]string{"a": cp, "b": cp}, "the cluster stops when one of them does"},
		{"one in git, one new", map[string]string{"a": cp}, "a,b", 1, "", map[string]string{"b": worker}, "b will be a worker"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out := testkit.CaptureUI(t)

			b := bootstrapperWith(c.machines, c.answers)
			b.o.ControlPlaneNodes = c.flag

			var asked strings.Builder

			b.p.Out = &asked

			if err := b.settleRoles(strings.Split(c.add, ",")); err != nil {
				t.Fatal(err)
			}

			if !maps.Equal(b.roles, c.want) {
				t.Errorf("roles %v, want %v", b.roles, c.want)
			}

			if !strings.Contains(out.String(), c.says) {
				t.Errorf("no %q in\n%s", c.says, out)
			}

			if (asked.Len() > 0) != (c.answers != "") {
				t.Errorf("asked: %q", asked.String())
			}
		})
	}

	// Nobody to ask: the defaults, said.
	out := testkit.CaptureUI(t)
	b := bootstrapperWith(nil, "")
	b.p = &ui.Prompter{Yes: true}

	if err := b.settleRoles([]string{"a", "b"}); err != nil || b.roles["a"] != cp || b.roles["b"] != worker {
		t.Errorf("--yes: %v, %v\n%s", b.roles, err, out)
	}

	for in, ok := range map[string]bool{"1": true, "3": true, "5": true, "0": false, "2": false, "4": false, "x": false} {
		if err := checkControlPlaneNodes(in, 0); (err == nil) != ok {
			t.Errorf("checkControlPlaneNodes(%q): %v", in, err)
		}
	}

	if checkControlPlaneNodes("1", 3) == nil {
		t.Error("fewer control plane nodes than there are")
	}
}
