package setup

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// CmdZotCluster configures the registry cache in the cluster: zot's chart for Flux (or
// helm), its Secret in the cluster, and the machines' mirrors at its address. thyra writes
// the config; Flux (or helm) runs zot.
func CmdZotCluster(fs *flag.FlagSet) cli.RunIn {
	address := fs.String("address", "", "the LoadBalancer address the machines will reach zot at, IP or IP:port (port "+zot.DefaultPort+")")
	storageClass := fs.String("storage-class", "", "a storage class for keeping the cache on a volume (default: none, so a new pod starts with an empty cache)")
	size := fs.String("size", "20Gi", "the volume's size, with --storage-class")
	out := fs.String("out", "", "folder for the chart's values without Flux (default: deploy/zot). With Flux, the manifests go in infrastructure/storage/zot")

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		if *address == "" {
			return errors.New("we need the LoadBalancer IP that the machines will reach zot at, e.g. --address 192.0.2.50")
		}

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		ui.Section("Registry cache in the cluster")

		cache, err := registry.ConfigureZot(w, *address, nil)
		if err != nil {
			return err
		}

		cache.Say()

		c := zot.InCluster{Address: cache.Address, StorageClass: *storageClass, Size: *size}

		var written []string

		if synced := flux.SyncPath(w); synced != "" {
			written, err = writeZotForFlux(w, synced, c)
		} else {
			written, err = writeZotValues(w, *out, c)
		}

		if err != nil {
			return err
		}

		if err := applyZotSecret(w, inv); err != nil {
			ui.Warn("Couldn't put the Secret %s/%s in the cluster (%v)", zot.Namespace, zot.SecretName, err)
			ui.Hint("Once the cluster answers, run %s again", ui.Code("thyra zot cluster --address "+*address))
		} else {
			ui.OK("Created the Secret %s/%s in the cluster, with the config, logins, and certificate for zot", zot.Namespace, zot.SecretName)
		}

		ui.Box("Next",
			"Start by committing and pushing "+strings.Join(append(written, w.Path("common", registry.MirrorsFile)), ", ")+".",
			"Once `thyra zot status` says that zot answers at "+c.Address+", run `thyra sync` to make the machines use it.",
			"If you build your own installer, you also have to push it there with `thyra os installer`.",
			"Lastly, you can stop the zot on this computer with `thyra zot down`.",
		)

		return nil
	}
}

// writeZotForFlux writes zot's folder in infrastructure/. Its HelmRelease has the address, so that one is
// written again each time. It returns what to commit.
func writeZotForFlux(w *workspace.Workspace, synced string, c zot.InCluster) ([]string, error) {
	part, err := c.Part()
	if err != nil {
		return nil, err
	}

	dir := scaffold.InfrastructurePath(synced) + "/storage/zot"

	if err := os.Remove(filepath.Join(w.Root, filepath.FromSlash(dir), "helm-release.yaml")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	if _, err := scaffold.WriteParts(w.Root, scaffold.Values{TalosPath: w.Path(), FluxPath: synced}, part); err != nil {
		return nil, err
	}

	ui.Item(dir+"/", "zot's chart and a HelmRelease, for Flux")

	return []string{dir + "/", synced + "/"}, nil
}

// writeZotValues writes the values for zot's chart, for a cluster without Flux. It returns what to commit.
func writeZotValues(w *workspace.Workspace, dir string, c zot.InCluster) ([]string, error) {
	data, err := c.ValuesFile()
	if err != nil {
		return nil, err
	}

	file := filepath.Join(cmp.Or(dir, filepath.Join("deploy", "zot")), "values.yaml")

	if err := os.MkdirAll(filepath.Join(w.Root, filepath.Dir(file)), 0o755); err != nil {
		return nil, err
	}

	ui.Item(file, "the values for zot's chart. Install it with helm upgrade --install zot "+zot.Chart+" --version "+zot.ChartVersion+" -n "+zot.Namespace+" -f "+file)

	return []string{file}, os.WriteFile(filepath.Join(w.Root, file), data, 0o644)
}

// applyZotSecret creates or updates the Secret with .thyra/zot's files, with a cluster
// admin minted from the bundle for the occasion.
func applyZotSecret(w *workspace.Workspace, inv *render.Inventory) error {
	bundle, err := w.Bundle()
	if err != nil {
		return err
	}

	kube, err := rollout.AdminKube(bundle, inv.Cluster.Endpoint)
	if err != nil {
		return err
	}

	data, err := registry.ZotFiles(w)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	return applySecret(ctx, kube, zot.Namespace, zot.SecretName, data)
}
