package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/render"
)

// cmdClusterEnv prints the Cluster's variables, the built-in ones and its own, as shell
// assignments for scripts: eval "$(thyra cluster env)".
func cmdClusterEnv(args []string) error {
	fs := flag.NewFlagSet("cluster env", flag.ContinueOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml (THYRA_DIR, else THYRA_PATH; in a workspace, its own)")

	if pos, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return errors.New("usage: thyra cluster env [--dir <folder>]")
	}

	inv, err := render.LoadInventory(*dir)
	if err != nil {
		return err
	}

	vars, err := inv.Vars()
	if err != nil {
		return err
	}

	vars["THYRA_ENROL_URL"] = inv.Spec.Enrolment.URL
	vars["THYRA_URL_SERIAL"] = fmt.Sprint(inv.Spec.Enrolment.SerialOrDefault())
	vars["THYRA_ENROL_CA"] = ""

	if ca := inv.Spec.Enrolment.CAFile; ca != "" {
		vars["THYRA_ENROL_CA"] = *dir + "/" + ca
	}

	return writeShellVars(os.Stdout, vars)
}

// writeShellVars writes KEY='value' lines, sorted, safe to eval in a POSIX shell.
func writeShellVars(w io.Writer, vars map[string]string) error {
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}

	slices.Sort(keys)

	for _, k := range keys {
		if _, err := fmt.Fprintf(w, "%s='%s'\n", k, strings.ReplaceAll(vars[k], "'", `'\''`)); err != nil {
			return err
		}
	}

	return nil
}
