package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

func RoleWords(role string) string {
	if role == v1alpha1.RoleControlPlane {
		return "control plane"
	}

	return role
}

var ErrStopped = errors.New("stopped. Nothing has changed")

// Missing is the error of a command that was given too few names, or too many: what it needs,
// and how to write that. The rest of its help is a --help away.
func Missing(what, usage string) error {
	line, _, _ := strings.Cut(usage, "\n")
	line = strings.TrimPrefix(line, "usage: ")

	return fmt.Errorf("we need %s: %s (add --help for more)", what, line)
}

// WhichMachine is missing for a command on one of the cluster's machines, and says which there are.
func WhichMachine(usage string) error {
	err := Missing("the name of a machine", usage)

	if names := MachineNames(); len(names) > 0 {
		return fmt.Errorf("%w. The cluster has %s", err, ui.List(names, "machines"))
	}

	return err
}

// MachineNames are the machines in the cluster's folder, for completion and hints. None are when
// it can't be read.
func MachineNames() []string {
	w, err := workspace.Find(".")
	if err != nil {
		return nil
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return nil
	}

	names := make([]string, len(inv.Machines))
	for i, m := range inv.Machines {
		names[i] = m.Name
	}

	return names
}

// UnknownMachine is the error for a name that no machine in where has.
func UnknownMachine(name, where string, names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("there's no machine %s in %s, and no other machines either", name, where)
	}

	return fmt.Errorf("there's no machine %s in %s, only %s", name, where, ui.List(names, "others"))
}

func SplitList(s string) []string {
	var out []string

	for f := range strings.SplitSeq(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}

	return out
}
