package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const renderUsage = "render [flags] <machine>... | --all"

// cmdRender renders configs from the cluster's folder on this machine, with the
// variables its Cluster gives (${TALOS_VERSION} and the like).
func cmdRender(args []string) error {
	fs := flag.NewFlagSet("render", flag.ExitOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml (THYRA_DIR, else THYRA_PATH; in a workspace, its own)")
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	throwaway := fs.Bool("throwaway-secrets", false, "use made-up secrets, which is enough to check the configs, but not for real machines")
	out := fs.String("out", "", "folder for <machine>.yaml (and talosconfig), which hold the cluster's private keys (default: .thyra/render in a cluster repository, else build)")
	endpoint := fs.String("talosconfig-endpoint", "", "also write a talosconfig with this endpoint and node")
	check := fs.Bool("check", false, "only check the configs, without writing them")
	all := fs.Bool("all", false, "every machine in machines/")
	registryAuth := registryAuthFlag(fs)

	targets, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if *throwaway && os.Getenv("THYRA_SECRETS") == *secretsFile {
		*secretsFile = "" // the environment's (or the workspace's) bundle gives way to --throwaway-secrets
	}

	inv, err := loadCluster(*dir)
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
			classes, err := render.Classes(*dir)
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
		return whichMachine("thyra " + renderUsage)
	}

	vars, err := inv.Vars()
	if err != nil {
		return err
	}

	r := &render.Renderer{Dir: *dir, TalosVersion: inv.Spec.Talos.Version, Vars: vars}

	if !*throwaway {
		if r.SecretDocs, err = readRegistryAuth(*registryAuth); err != nil {
			return err
		}
	}

	if r.Secrets, err = loadSecrets(*secretsFile, *throwaway, r.TalosVersion); err != nil {
		return err
	}

	if *out == "" {
		if *out, err = secretFolder(workspace.RenderDir, "build"); err != nil {
			return err
		}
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

	if !*check && !*throwaway {
		warnTracked(filepath.Join(*out, targets[0]+".yaml"), "the cluster's private keys")
	}

	return nil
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

func loadSecrets(path string, throwaway bool, talosVersion string) (*secrets.Bundle, error) {
	switch {
	case throwaway && path != "":
		return nil, errors.New("use either --secrets or --throwaway-secrets, not both")
	case throwaway:
		return render.ThrowawaySecrets(talosVersion)
	case path == "":
		return nil, errors.New("we need the cluster's secrets for this. Point to them with --secrets, or use --throwaway-secrets if you only want to check the configs")
	default:
		return secrets.LoadBundle(path)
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
