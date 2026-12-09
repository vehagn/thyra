package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/render"
)

const renderUsage = "render [flags] <target>... | --all   (target: coordinator or a machine name)"

// list is a repeatable string flag.
type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

// cmdRender renders configs from talos/ on this machine. Variables (${TALOS_VERSION} and
// the like) come from the environment, which the justfile fills from versions.env and
// .secrets/.
func cmdRender(args []string) error {
	fs := flag.NewFlagSet("render", flag.ExitOnError)
	talosDir := fs.String("talos", "talos", "the talos/ folder")
	secretsFile := fs.String("secrets", "", "Talos secrets bundle (talosctl gen secrets)")
	throwaway := fs.Bool("throwaway-secrets", false, "use a fresh secrets bundle; for checks, never for real machines")
	out := fs.String("out", "build", "folder for <target>.yaml (and talosconfig)")
	endpoint := fs.String("talosconfig-endpoint", "", "also write a talosconfig with this endpoint and node")
	check := fs.Bool("check", false, "render and validate only, write nothing")
	all := fs.Bool("all", false, "every machine in machines.yaml (not the coordinator)")

	var patches, etcFiles list

	fs.Var(&patches, "patch", "extra document for the coordinator (repeatable)")
	fs.Var(&etcFiles, "etc-file", "name=path: a local file as an EtcFileConfig for the coordinator (repeatable)")

	targets, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(*talosDir)
	if err != nil {
		return err
	}

	if *all {
		for _, m := range inv.Machines {
			targets = append(targets, m.Name)
		}
	}

	if len(targets) == 0 {
		return errors.New("usage: thyra " + renderUsage)
	}

	r := &render.Renderer{TalosDir: *talosDir, TalosVersion: os.Getenv("TALOS_VERSION"), Vars: environ()}

	if r.Secrets, err = loadSecrets(*secretsFile, *throwaway, r.TalosVersion); err != nil {
		return err
	}

	if r.CoordinatorExtras, err = extraDocs(patches, etcFiles); err != nil {
		return err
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

	return nil
}

func renderTarget(r *render.Renderer, inv *render.Inventory, target string) (*render.Result, error) {
	if target == render.Coordinator {
		return r.Coordinator()
	}

	m, ok := inv.Machine(target)
	if !ok {
		return nil, errors.New("not in machines.yaml")
	}

	return r.Machine(inv.Cluster, m)
}

func loadSecrets(path string, throwaway bool, talosVersion string) (*secrets.Bundle, error) {
	switch {
	case throwaway && path != "":
		return nil, errors.New("--secrets and --throwaway-secrets exclude each other")
	case throwaway:
		contract, err := config.ParseContractFromVersion(talosVersion)
		if err != nil {
			return nil, fmt.Errorf("TALOS_VERSION %q: %w", talosVersion, err)
		}

		return secrets.NewBundle(secrets.NewClock(), contract)
	case path == "":
		return nil, errors.New("--secrets is required (or --throwaway-secrets for a check)")
	default:
		return secrets.LoadBundle(path)
	}
}

func extraDocs(patches, etcFiles []string) ([]render.Document, error) {
	var docs []render.Document

	for _, p := range patches {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}

		docs = append(docs, render.Document{Name: p, Data: data})
	}

	for _, spec := range etcFiles {
		name, path, ok := strings.Cut(spec, "=")
		if !ok {
			return nil, fmt.Errorf("--etc-file %q: want name=path", spec)
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}

		docs = append(docs, render.EtcFile(name, data, 0o600))
	}

	return docs, nil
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

// environ is the environment as a map, for ${VAR} substitution.
func environ() map[string]string {
	env := map[string]string{}

	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}

	return env
}
