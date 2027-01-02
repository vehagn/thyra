package cluster

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	flag "github.com/spf13/pflag"
	"golang.org/x/term"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// maxAccessTTL bounds the certificates talosconfig and kubeconfig mint. Neither Talos nor
// Kubernetes can revoke a client certificate, so a lost file is only safe once it expires.
const maxAccessTTL = 7 * 24 * time.Hour

const defaultAccessTTL = 12 * time.Hour

// access is what talosconfig and kubeconfig share: the bundle, the inventory in machineconfig/
// and how long the certificate should last.
type access struct {
	w      *workspace.Workspace
	bundle *secrets.Bundle
	inv    *render.Inventory
	ttl    time.Duration
	out    string
}

func accessFlags(fs *flag.FlagSet) *access {
	a := &access{}
	fs.DurationVar(&a.ttl, "ttl", defaultAccessTTL, "how long the certificate is valid (at most 168h, since it can't be revoked)")
	fs.StringVar(&a.out, "out", "", "where to save it, readable only by you (default: .thyra/ if you're on a terminal, otherwise standard output)")

	return a
}

func (a *access) open(w *workspace.Workspace) (err error) {
	if a.ttl <= 0 || a.ttl > maxAccessTTL {
		return fmt.Errorf("--ttl must be between 1s and %s", maxAccessTTL)
	}

	a.w = w

	if a.bundle, err = (&Checkout{Workspace: w}).Bundle(); err == nil {
		a.inv, err = render.LoadInventory(w.ClusterDir())
	}

	return err
}

// write writes a config for tool to the file it was asked for. Without one, it prints it for a
// pipe or a redirect, and on a terminal it goes to name in .thyra/: private keys are nothing to
// look at.
func (a *access) write(data []byte, tool, name string) error {
	variable := ""

	if a.out == "" && term.IsTerminal(int(os.Stdout.Fd())) {
		a.out, variable = a.w.File(name), strings.ToUpper(name)
	}

	if a.out == "" {
		_, err := os.Stdout.Write(data)

		return err
	}

	// Replace rather than rewrite, so the file is never readable by others, even if an
	// older one was.
	_ = os.Remove(a.out)

	if err := os.WriteFile(a.out, data, 0o600); err != nil {
		return err
	}

	ui.Item(a.out, "for "+tool+", valid until "+time.Now().Add(a.ttl).Local().Format("2006-01-02 15:04"))
	warnTracked(a.out, "admin access to the cluster")

	if variable != "" {
		ui.Hint("To use it in this terminal, run %s", ui.Code("export "+variable+"="+a.out))
	}

	return nil
}

// CmdTalosConfig mints a talosconfig for the operator from the secrets bundle: the
// control plane nodes among the Machines are its endpoints.
func CmdTalosConfig(fs *flag.FlagSet) cli.RunIn {
	a := accessFlags(fs)
	roleName := fs.String("role", string(role.Admin), "Talos role: os:admin, os:operator, os:reader or os:etcd:backup")

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		if err := a.open(w); err != nil {
			return err
		}

		return a.talosConfig(*roleName)
	}
}

func (a *access) talosConfig(roleName string) error {
	if _, unknown := role.Parse([]string{roleName}); len(unknown) > 0 {
		return fmt.Errorf("unknown role %q", roleName)
	}

	cps := a.inv.ControlPlaneAddresses()
	if len(cps) == 0 {
		return errors.New("there's no control plane node with an address yet. You can set up the first one with thyra bootstrap")
	}

	cfg, err := rollout.TalosConfigFor(a.bundle, a.inv.Cluster.Name, cps, a.ttl, role.Role(roleName))
	if err != nil {
		return err
	}

	// Without nodes, talosctl asks for -n on every call: default to the first control plane node.
	cfg.Contexts[cfg.Context].Nodes = cps[:1]

	data, err := cfg.Bytes()
	if err != nil {
		return err
	}

	return a.write(data, "talosctl", workspace.TalosConfig)
}

// CmdKubeConfig mints a cluster-admin kubeconfig for the operator from the secrets bundle.
func CmdKubeConfig(fs *flag.FlagSet) cli.RunIn {
	a := accessFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		if err := a.open(w); err != nil {
			return err
		}

		return a.kubeConfig()
	}
}

func (a *access) kubeConfig() error {
	if a.inv.Cluster.Endpoint == "" {
		return errors.New("Kubernetes isn't running yet, since there's no endpoint in cluster.yaml, and no control plane nodes. You can set it up with thyra bootstrap")
	}

	rc, err := rollout.AdminKubeConfigFor(a.bundle, a.inv.Cluster.Endpoint, a.ttl)
	if err != nil {
		return err
	}

	name := a.inv.Cluster.Name
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[name] = &clientcmdapi.Cluster{Server: rc.Host, CertificateAuthorityData: rc.TLSClientConfig.CAData}
	cfg.AuthInfos["admin@"+name] = &clientcmdapi.AuthInfo{
		ClientCertificateData: rc.TLSClientConfig.CertData,
		ClientKeyData:         rc.TLSClientConfig.KeyData,
	}
	cfg.Contexts["admin@"+name] = &clientcmdapi.Context{Cluster: name, AuthInfo: "admin@" + name}
	cfg.CurrentContext = "admin@" + name

	data, err := clientcmd.Write(*cfg)
	if err != nil {
		return err
	}

	return a.write(data, "kubectl", workspace.KubeConfig)
}

// WriteAccess writes your own access into .thyra/, with the control plane nodes as they are now: what
// thyra talosconfig and thyra kubeconfig save there.
func WriteAccess(w *workspace.Workspace) error {
	a := &access{ttl: defaultAccessTTL, out: w.File(workspace.TalosConfig)}
	if err := a.open(w); err != nil {
		return err
	}

	if err := a.talosConfig(string(role.Admin)); err != nil {
		return err
	}

	a.out = w.File(workspace.KubeConfig)

	return a.kubeConfig()
}
