package bootstrap

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
)

// nodeNames are the machines to wait for: --nodes, else the answer to a question. With
// machines in git already it asks how many more there are, none by default.
func (b *bootstrapper) nodeNames() ([]string, error) {
	if b.o.Nodes != "" {
		return parseNodes(b.o.Nodes, nil)
	}

	if b.o.RestoreEtcd != "" { // the machines it had
		return nil, nil
	}

	machines := b.machines()

	have := make([]string, len(machines))
	for i, m := range machines {
		have[i] = m.Name
	}

	question, def := "How many machines? (Or their names, comma-separated)", "1"
	if len(have) > 0 {
		question, def = "How many more machines? (Or their names, comma-separated)", "0"
	}

	read := func(s string) ([]string, error) {
		if s == "0" && len(have) > 0 {
			return nil, nil
		}

		return parseNodes(s, have)
	}

	spec, err := b.p.AskValid(question, def, func(s string) error {
		_, err := read(s)

		return err
	})
	if err != nil {
		return nil, err
	}

	return read(spec)
}

var nodeName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)

// parseNodes reads a count of machines, or their names. A count is node-1, node-2 and so
// on, past the names in have.
func parseNodes(spec string, have []string) ([]string, error) {
	if n, err := strconv.Atoi(spec); err == nil {
		if n < 1 || n > 64 {
			return nil, errors.New("Type a number from 1 to 64, or the names")
		}

		names := make([]string, 0, n)

		for i := 1; len(names) < n; i++ {
			if name := fmt.Sprintf("node-%d", i); !slices.Contains(have, name) {
				names = append(names, name)
			}
		}

		return names, nil
	}

	names := strings.Split(spec, ",")
	for i, n := range names {
		names[i] = strings.TrimSpace(n)
	}

	return names, checkNames(names, have)
}

// checkNames accepts names for new machines, when have are there already.
func checkNames(names, have []string) error {
	for i, n := range names {
		switch {
		case !nodeName.MatchString(n):
			return fmt.Errorf("%q can't be a machine's name. Use lower-case letters, digits, and -", n)
		case slices.Contains(names[:i], n):
			return fmt.Errorf("%s is listed twice", n)
		case slices.Contains(have, n):
			return fmt.Errorf("%s is already one of the cluster's machines", n)
		}
	}

	return nil
}

// settleRoles decides which of the machines that aren't in machines/ yet become control
// plane nodes, and says so before anything is built: a machine keeps its role until it is
// reinstalled. Where there is something to choose, it asks how many control plane nodes the
// cluster should have in the end, so machines that come one at a time can become them too.
func (b *bootstrapper) settleRoles(names []string) error {
	added := b.missing(names)
	if len(added) == 0 {
		return nil
	}

	have, machines := 0, len(b.machines())

	for _, m := range b.machines() {
		if m.Role == render.RoleControlPlane {
			have++
		}
	}

	ui.Section("Roles")

	// A lone machine is a control plane node, and three are enough: between those is a choice.
	if b.o.ControlPlaneNodes == 0 && have < 3 && machines+len(added) > 1 {
		ui.Hint("Control plane nodes run etcd, which needs most of them to be up. With 3 you can lose one, whereas")
		ui.Hint("with 1 you can't lose any. The other machines become workers. A machine keeps its role until it's reinstalled")

		def := have + newControlPlaneNodes(have, machines, len(added), 0)

		answer, err := b.p.AskValid("How many control plane nodes in total? (Count the machines you'll add later as well)", strconv.Itoa(def), func(s string) error {
			return checkControlPlaneNodes(s, have)
		})
		if err != nil {
			return err
		}

		b.o.ControlPlaneNodes, _ = strconv.Atoi(answer)
	}

	add := newControlPlaneNodes(have, machines, len(added), b.o.ControlPlaneNodes)
	b.roles = make(map[string]string, len(added))

	for i, n := range added {
		b.roles[n] = v1alpha1.RoleWorker
		if i < add {
			b.roles[n] = v1alpha1.RoleControlPlane
		}
	}

	sayRole(added[:add], "a control plane node", "control plane nodes")
	sayRole(added[add:], "a worker", "workers")

	switch total := have + add; {
	case total == 2:
		ui.Warn("With 2 control plane nodes, the cluster stops when one of them does. That's worse than having 1, so add a third soon")
	case total%2 == 0:
		ui.Warn("With %d control plane nodes you can lose %d, the same as with %d. An odd number is better", total, (total-1)/2, total-1)
	}

	return nil
}

func sayRole(names []string, one, many string) {
	switch len(names) {
	case 0:
	case 1:
		ui.OK("%s will be %s", ui.Style(ui.Bold, names[0]), one)
	default:
		ui.OK("%s will be %s", ui.Style(ui.Bold, strings.Join(names, ", ")), many)
	}
}

// checkControlPlaneNodes accepts how many control plane nodes the cluster should have, when have are
// there already.
func checkControlPlaneNodes(s string, have int) error {
	n, err := strconv.Atoi(strings.TrimSpace(s))

	switch {
	case err != nil || n < 1:
		return errors.New("Type a number, e.g. 1, 3, or 5")
	case n < have:
		return fmt.Errorf("There are already %d. A control plane node only becomes a worker when it's reinstalled", have)
	case n == 2:
		return errors.New("With 2 control plane nodes, the cluster stops when one of them does. Choose 1 or 3")
	case n%2 == 0:
		return fmt.Errorf("With %d control plane nodes you can lose %d, the same as with %d. Choose %d or %d", n, (n-1)/2, n-1, n-1, n+1)
	}

	return nil
}

// newControlPlaneNodes is how many of the new machines become control plane nodes, when the cluster
// should have want in all. Without a want it is three once there are three machines, else
// one, and never an even number: etcd with two members stops when either does, which is
// worse than one.
func newControlPlaneNodes(have, machines, adding, want int) int {
	if want > 0 {
		return max(0, min(want-have, adding))
	}

	want = 1
	if machines+adding >= 3 {
		want = 3
	}

	add := max(0, min(want-have, adding))
	if (have+add)%2 == 0 && add > 0 {
		add--
	}

	return add
}
