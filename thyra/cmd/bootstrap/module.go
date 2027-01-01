package bootstrap

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"k8s.io/client-go/kubernetes"

	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// moduleRun is a bootstrap, as a module sees it.
type moduleRun struct {
	b      *bootstrapper
	bundle *secrets.Bundle
}

func (r moduleRun) Workspace() *workspace.Workspace { return r.b.w }

func (r moduleRun) UI() modules.UI { return setup.ModuleUI(r.b.p, &r.b.o.Options) }

func (r moduleRun) Kubernetes() (kubernetes.Interface, error) {
	return rollout.AdminKube(r.bundle, r.b.inv.Cluster.Endpoint)
}

func (r moduleRun) Pushed(who string) (bool, error) { return r.b.canPull(who) }

func (moduleRun) Done(what, about string) { ui.Item(what, about) }

// kubernetes has each module do what it needs once Kubernetes answers.
func (r moduleRun) kubernetes(ctx context.Context) error {
	for _, m := range setup.Installed(r.b.w) {
		if m.Kubernetes == nil {
			continue
		}

		if err := m.Kubernetes(ctx, r); err != nil {
			return fmt.Errorf("%s: %w", m.Title, err)
		}
	}

	return nil
}

// ready says if a file in bootstrap/ can be applied now. One that no module has is yours, and can.
func (r moduleRun) ready(name string) (bool, error) {
	for _, m := range setup.Installed(r.b.w) {
		if m.Ready != nil && filepath.Base(m.BootstrapFile(r.b.w.Path())) == name {
			return m.Ready(r)
		}
	}

	return true, nil
}
