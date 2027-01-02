package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/installerbuilder"
	"github.com/vehagn/thyra/thyra/modules/tuppr"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// ClusterBuildsUsage is the help of thyra os cluster-builds.
const ClusterBuildsUsage = `usage: thyra os cluster-builds

Have the cluster build its installers. When the version of Talos or the extensions change in git,
Flux starts a build of the installers that the registry doesn't have. They're signed with the same
keys as the ones you build here, so this copies those keys to a Secret in the cluster.

Everyone who can push to the repository, or who takes over the cluster, can then get hold of the keys,
and sign an operating system that your machines trust. That's why we ask first. If you don't want that,
keep building the installers here with thyra os installer.

You need an installer of your own (spec.os.installer), Flux, and a registry that's always running.
Run it again if you've changed the keys, the registry, or its login.`

// CmdClusterBuilds is thyra os cluster-builds: have a cluster that's running build its installers,
// or give it the keys again.
func CmdClusterBuilds(fs *flag.FlagSet) cli.RunIn {
	yes := fs.Bool("yes", false, "don't ask before copying the keys to the cluster")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		b, err := newClusterBuilds(w)
		if err != nil {
			return err
		}

		ui.Section("Installer builds in the cluster")

		if ok, err := b.agreed(*yes); err != nil || !ok {
			return err
		}

		written, err := b.write()
		if err != nil {
			return err
		}

		if err := b.sayWhatTupprLacks(written); err != nil {
			return err
		}

		if err := askPushLogin(ui.NewPrompter(false), w, b.cluster.Installer); err != nil {
			return err
		}

		if err := b.giveKeys(ctx); err != nil {
			return err
		}

		if len(written) > 0 {
			ui.Box("Next", "Commit and push "+scaffold.InfrastructurePath(b.synced)+"/ and "+b.synced+"/.",
				"Flux then starts the first build, which has nothing to do if the installer is already there.")
		}

		return nil
	}
}

// clusterBuilds turns on the builds of installers in a cluster that's running.
type clusterBuilds struct {
	w   *workspace.Workspace
	inv *render.Inventory
	// cluster is what the modules' files are filled in with, and synced the folder that Flux syncs.
	cluster *modules.Cluster
	synced  string
	ui      modules.UI
}

func newClusterBuilds(w *workspace.Workspace) (*clusterBuilds, error) {
	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return nil, err
	}

	t := inv.Spec.OS
	if t.Installer == "" {
		return nil, errors.New("the machines install from the Image Factory, which builds the installers for you. This is for an installer of your own (spec.os.installer in cluster.yaml)")
	}

	if err := buildsOverTLS(w, t.Installer); err != nil {
		return nil, err
	}

	synced := flux.SyncPath(w)
	if synced == "" {
		return nil, fmt.Errorf("this needs Flux, which starts the builds, and there's no %s/20-flux.yaml here", scaffold.BootstrapPath(w.Path()))
	}

	return &clusterBuilds{
		w: w, inv: inv, synced: synced, ui: moduleUI{ui.NewPrompter(true), &Options{}},
		cluster: &modules.Cluster{Workspace: w, OwnInstaller: true, ClusterBuilds: true, Values: scaffold.Values{
			Name: inv.Cluster.Name, TalosVersion: t.Version, KubernetesVersion: inv.Cluster.KubernetesVersion, Distribution: t.Distribution,
			DistributionTitle: distro.MustGet(t.Distribution).Title, Installer: t.Installer, TalosPath: w.Path(), FluxPath: synced,
			SecureBoot: t.SecureBoot,
		}},
	}, nil
}

// agreed asks whether to copy the keys to the cluster. It only does so the first time: after that, the
// cluster has them already.
func (b *clusterBuilds) agreed(yes bool) (bool, error) {
	if images.ClusterBuilds(b.w) {
		return true, nil
	}

	installerbuilder.Warn(b.ui, b.cluster.SecureBoot)

	p := ui.NewPrompter(yes)
	if !yes && !p.Interactive() {
		return false, errors.New("this copies the keys to the cluster, so it needs a yes from you. Run it in a terminal, or add --yes")
	}

	ok, err := p.YesNo("Copy the keys to the cluster?", yes)
	if err == nil && !ok {
		ui.Info("Nothing has changed")
	}

	return ok, err
}

// write writes the files for the builds, and those that have tuppr upgrade Talos, if the cluster has it.
// What's there already stays as it is. It returns what it wrote.
func (b *clusterBuilds) write() ([]string, error) {
	var written []string

	hasTuppr := Installed(b.w).Has(tuppr.Name)

	for _, m := range NewModules(&Options{}) {
		switch {
		case m.Name == installerbuilder.Name:
		case m.Name == tuppr.Name && hasTuppr:
			if err := b.forgetLists(m); err != nil {
				return nil, err
			}
		default:
			continue
		}

		if err := m.Setup(b.ui, b.cluster); err != nil {
			return nil, err
		}

		files, err := scaffold.WriteParts(b.w.Root, b.cluster.Values, m.Part())
		if err != nil {
			return nil, err
		}

		written = append(written, files...)
	}

	if _, err := images.WriteMachineList(b.w); err != nil {
		return nil, err
	}

	ui.FileTree(written)

	return written, nil
}

// forgetLists removes the files that list what's in tuppr's config/, so that they're written again with Talos
// in them too. Until now, tuppr only upgraded Kubernetes. Those that you've changed stay.
func (b *clusterBuilds) forgetLists(m *modules.Module) error {
	before := *b.cluster
	before.ClusterBuilds = false

	if err := m.Setup(b.ui, &before); err != nil {
		return err
	}

	config := tuppr.ConfigFolder(b.synced)

	return scaffold.RemoveUnchanged(b.w.Root, b.cluster.Values, m.Part(), config+"/kustomization.yaml", config+"/"+scaffold.FluxKustomization)
}

// sayWhatTupprLacks warns about the files that we left as they were, and that tuppr can't upgrade Talos with.
func (b *clusterBuilds) sayWhatTupprLacks(written []string) error {
	hint := func() {
		ui.Hint("To get a new one, delete the file and run %s again", ui.Code("thyra os cluster-builds"))
	}

	// It's from before tuppr had to look for installers, so it has no login for a private registry.
	if chart := tuppr.ChartFile(b.synced); slices.Contains(written, tuppr.TalosFile(b.synced)) && !slices.Contains(written, chart) {
		ui.Warn("We left %s as it was, so tuppr has no login for the registry, which it may need to upgrade the OS", chart)
		hint()
	}

	for _, x := range []struct{ file, needs string }{
		{"kustomization.yaml", path.Base(tuppr.TalosFile(b.synced))},
		{scaffold.FluxKustomization, installerbuilder.Name},
	} {
		file := tuppr.ConfigFolder(b.synced) + "/" + x.file

		data, err := os.ReadFile(filepath.Join(b.w.Root, filepath.FromSlash(file)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}

		if err == nil && !bytes.Contains(data, []byte(x.needs)) {
			ui.Warn("We left %s as it was, since you've changed it, but tuppr can't upgrade the OS until it has %s in it", file, x.needs)
			hint()
		}
	}

	return nil
}

// giveKeys gives the cluster the keys, and the logins.
func (b *clusterBuilds) giveKeys(ctx context.Context) error {
	bundle, err := b.w.Bundle()
	if err != nil {
		return err
	}

	kube, err := rollout.AdminKube(bundle, b.inv.Cluster.Endpoint)
	if err != nil {
		return err
	}

	if err := applyInstallerSecrets(ctx, kube, b.w, ui.Item); err != nil {
		return fmt.Errorf("couldn't give the cluster the keys (%w). Once it answers, run thyra os cluster-builds again", err)
	}

	return nil
}
