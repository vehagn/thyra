package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const renderUsage = "render [flags] <machine>... | --all"

// CmdRender renders configs from the cluster's folder on this machine, with the
// variables its Cluster gives (${TALOS_VERSION} and the like).
func CmdRender(fs *flag.FlagSet) cli.RunIn {
	throwaway := fs.Bool("throwaway-secrets", false, "use made-up secrets, which is enough to check the configs, but not for real machines")
	out := fs.String("out", "", "folder for <machine>.yaml (and talosconfig), which hold the cluster's private keys (default: .thyra/render)")
	endpoint := fs.String("talosconfig-endpoint", "", "also write a talosconfig with this endpoint and node")
	check := fs.Bool("check", false, "only check the configs, without writing them")
	all := fs.Bool("all", false, "every machine in machines/")

	return func(_ context.Context, w *workspace.Workspace, targets []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		if *all {
			for _, m := range inv.Machines {
				targets = append(targets, m.Name)
			}

			// Before any machine is listed, a check still renders one of each role, so the
			// documents in common/, the role folders and classes/ are validated from day one.
			if *check && len(inv.Machines) == 0 {
				classes, err := render.Classes(w.ClusterDir())
				if err != nil {
					return err
				}

				inv.Machines = sampleMachines(classes)
				if inv.Cluster.Endpoint == "" {
					inv.Cluster.Endpoint = "https://192.0.2.10:6443"
				}
				for _, m := range inv.Machines {
					targets = append(targets, m.Name)
				}
			}
		}

		if len(targets) == 0 {
			return cli.WhichMachine("thyra " + renderUsage)
		}

		vars, err := inv.Vars()
		if err != nil {
			return err
		}

		r := &render.Renderer{Dir: w.ClusterDir(), TalosVersion: inv.Spec.Talos.Version, Vars: vars}

		if *throwaway {
			r.Secrets, err = render.ThrowawaySecrets(r.TalosVersion)
		} else if r.Secrets, err = (&Checkout{Workspace: w}).Bundle(); err == nil {
			r.SecretDocs, err = registry.LoginDocuments(w)
		}

		if err != nil {
			return err
		}

		if *out == "" {
			*out = w.File(workspace.RenderDir)
		}

		for _, target := range targets {
			res, err := renderTarget(r, inv, target)
			if err != nil {
				return fmt.Errorf("%s: %w", target, err)
			}

			if *check {
				fmt.Printf("%s: valid\n", target)

				continue
			}

			if err := writeResult(*out, target, *endpoint, res); err != nil {
				return err
			}
		}

		warnUnread(w)

		if !*check && !*throwaway {
			warnTracked(filepath.Join(*out, targets[0]+".yaml"), "the cluster's private keys")
		}

		return nil
	}
}

func renderTarget(r *render.Renderer, inv *render.Inventory, target string) (*render.Result, error) {
	m, ok := inv.Machine(target)
	if !ok {
		return nil, errors.New("there's no such machine in machines/")
	}

	return r.Machine(inv.Cluster, m)
}

// sampleMachines are one machine of each role, in every class at once.
func sampleMachines(classes []string) []render.Machine {
	return []render.Machine{
		{Name: "sample-controlplane", Role: render.RoleControlPlane, UUID: "00000000-0000-0000-0000-000000000001", Classes: classes},
		{Name: "sample-worker", Role: render.RoleWorker, UUID: "00000000-0000-0000-0000-000000000002", Classes: classes},
	}
}

// writeResult writes <out>/<target>.yaml, and <out>/talosconfig when endpoint is set. The
// folder is private: configs hold the cluster's keys.
func writeResult(out, target, endpoint string, res *render.Result) error {
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}

	path := filepath.Join(out, target+".yaml")
	if err := os.WriteFile(path, res.Config, 0o600); err != nil {
		return err
	}

	fmt.Println(path)

	if endpoint == "" {
		return nil
	}

	tc := res.TalosConfig
	for _, ctx := range tc.Contexts {
		ctx.Endpoints = []string{endpoint}
		ctx.Nodes = []string{endpoint}
	}

	path = filepath.Join(out, "talosconfig")
	if err := tc.Save(path); err != nil {
		return err
	}

	fmt.Println(path)

	return nil
}
