package main

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/vehagn/thyra/thyra/render"
)

// missing is the error of a command that was given too few names, or too many: what it needs,
// and how to write that. The rest of its help is a --help away.
func missing(what, usage string) error {
	line, _, _ := strings.Cut(usage, "\n")
	line = strings.TrimPrefix(line, "usage: ")

	return fmt.Errorf("we need %s: %s (add --help for more)", what, line)
}

// whichMachine is missing for a command on one of the cluster's machines, and says which there are.
func whichMachine(usage string) error {
	err := missing("the name of a machine", usage)

	if names := machineNames(); len(names) > 0 {
		return fmt.Errorf("%w. The cluster has %s", err, listed(names, "machines"))
	}

	return err
}

// machineNames are the machines in the cluster's folder, for completion and hints. None are when
// it can't be read.
func machineNames() []string {
	inv, err := render.LoadInventory(clusterDir())
	if err != nil {
		return nil
	}

	names := make([]string, len(inv.Machines))
	for i, m := range inv.Machines {
		names[i] = m.Name
	}

	return names
}

// unknownMachine is the error for a name that no machine in where has.
func unknownMachine(name, where string, names []string) error {
	if len(names) == 0 {
		return fmt.Errorf("there's no machine %s in %s, and no other machines either", name, where)
	}

	return fmt.Errorf("there's no machine %s in %s, only %s", name, where, listed(names, "others"))
}

// loadCluster reads the cluster's folder, and says so when this is no place for that.
func loadCluster(dir string) (*render.Inventory, error) {
	if !fileExists(filepath.Join(dir, render.ClusterFile)) {
		if _, err := needWorkspace(); err != nil {
			return nil, err
		}
	}

	return render.LoadInventory(dir)
}
