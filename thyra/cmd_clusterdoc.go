package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
)

const clusterUsage = "cluster env | schematic [--id] [--dir <folder>]"

// cmdCluster answers questions about the Cluster in a folder, for scripts:
//
//	thyra cluster env         the built-in variables and the cluster's own, as shell
//	                          assignments (eval "$(thyra cluster env)")
//	thyra cluster schematic   the schematic as the Image Factory takes it (--id: its ID)
func cmdCluster(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: thyra " + clusterUsage)
	}

	fs := flag.NewFlagSet("cluster "+args[0], flag.ExitOnError)
	dir := fs.String("dir", env("THYRA_PATH", plan.DefaultPath), "the folder with cluster.yaml (THYRA_PATH)")
	id := fs.Bool("id", false, "print the schematic's ID instead (schematic)")

	if pos, err := parseArgs(fs, args[1:]); err != nil {
		return err
	} else if len(pos) > 0 {
		return errors.New("usage: thyra " + clusterUsage)
	}

	inv, err := render.LoadInventory(*dir)
	if err != nil {
		return err
	}

	switch args[0] {
	case "env":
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
	case "schematic":
		if *id {
			sid, err := inv.Spec.Talos.SchematicID()
			if err != nil {
				return err
			}

			fmt.Println(sid)

			return nil
		}

		data, err := inv.Spec.Talos.Schematic.Marshal()
		if err != nil {
			return err
		}

		_, err = os.Stdout.Write(data)

		return err
	default:
		return errors.New("usage: thyra " + clusterUsage)
	}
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
