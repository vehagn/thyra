package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"golang.org/x/term"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/workspace"
)

// maxAccessTTL bounds the certificates talosconfig and kubeconfig mint. Neither Talos nor
// Kubernetes can revoke a client certificate, so a lost file is only safe once it expires.
const maxAccessTTL = 7 * 24 * time.Hour

// access is what talosconfig and kubeconfig share: the bundle, the inventory in machineconfig/
// and how long the certificate should last.
type access struct {
	bundle *secrets.Bundle
	inv    *render.Inventory
	ttl    time.Duration
	out    string
}

func openAccess(name string, args []string, extra func(*flag.FlagSet)) (*access, error) {
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml (THYRA_DIR, else THYRA_PATH; in a workspace, its own)")
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	ttl := fs.Duration("ttl", 12*time.Hour, "how long the certificate is valid (at most 168h, since it can't be revoked)")
	out := fs.String("out", "", "where to save it, readable only by you (default: .thyra/ if you're on a terminal in a cluster repository, otherwise standard output)")

	if extra != nil {
		extra(fs)
	}

	if _, err := parseArgs(fs, args); err != nil {
		return nil, err
	}

	switch {
	case *secretsFile == "":
		return nil, needSecrets("")
	case *ttl <= 0 || *ttl > maxAccessTTL:
		return nil, fmt.Errorf("--ttl must be between 1s and %s", maxAccessTTL)
	}

	bundle, err := secrets.LoadBundle(*secretsFile)
	if err != nil {
		return nil, err
	}

	inv, err := loadCluster(*dir)
	if err != nil {
		return nil, err
	}

	return &access{bundle: bundle, inv: inv, ttl: *ttl, out: *out}, nil
}

// write writes a config for tool to the file it was asked for. Without one, it prints it for a
// pipe or a redirect, and on a terminal it goes to name in .thyra/: private keys are nothing to
// look at.
func (a *access) write(data []byte, tool, name string) error {
	variable := ""

	if w, err := findWorkspace(); err == nil && a.out == "" && term.IsTerminal(int(os.Stdout.Fd())) {
		a.out, variable = w.File(name), strings.ToUpper(name)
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

	item(a.out, "for "+tool+", valid until "+time.Now().Add(a.ttl).Local().Format("2006-01-02 15:04"))
	warnTracked(a.out, "admin access to the cluster")

	if variable != "" {
		hintf("To use it in this terminal, run %s", code("export "+variable+"="+a.out))
	}

	return nil
}

// cmdTalosConfig mints a talosconfig for the operator from the secrets bundle: the
// control planes among the Machines are its endpoints.
func cmdTalosConfig(args []string) error {
	var roleName *string

	a, err := openAccess("talosconfig", args, func(fs *flag.FlagSet) {
		roleName = fs.String("role", string(role.Admin), "Talos role: os:admin, os:operator, os:reader or os:etcd:backup")
	})
	if err != nil {
		return err
	}

	if _, unknown := role.Parse([]string{*roleName}); len(unknown) > 0 {
		return fmt.Errorf("unknown role %q", *roleName)
	}

	cps := a.inv.ControlPlaneAddresses()
	if len(cps) == 0 {
		return errors.New("there's no control plane with an address yet. You can set up the first one with thyra bootstrap")
	}

	cfg, err := rollout.TalosConfigFor(a.bundle, a.inv.Cluster.Name, cps, a.ttl, role.Role(*roleName))
	if err != nil {
		return err
	}

	// Without nodes, talosctl asks for -n on every call: default to the first control plane.
	cfg.Contexts[cfg.Context].Nodes = cps[:1]

	data, err := cfg.Bytes()
	if err != nil {
		return err
	}

	return a.write(data, "talosctl", workspace.TalosConfig)
}

// cmdKubeConfig mints a cluster-admin kubeconfig for the operator from the secrets bundle.
func cmdKubeConfig(args []string) error {
	a, err := openAccess("kubeconfig", args, nil)
	if err != nil {
		return err
	}

	if a.inv.Cluster.Endpoint == "" {
		return errors.New("Kubernetes isn't running yet, since there's no endpoint in cluster.yaml, and no control planes. You can set it up with thyra bootstrap")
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
