package cluster

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// talosconfig and kubeconfig mint the operator's own access from the bundle, for the
// machines listed in machineconfig/, with certificates that expire.
func TestAccessConfigs(t *testing.T) {
	dir := t.TempDir()

	write := func(name, content string) {
		if err := workspace.WritePrivate(filepath.Join(dir, name), []byte(content)); err != nil {
			t.Fatal(err)
		}
	}

	write(testdocs.ClusterPath, testdocs.Cluster("https://192.0.2.10:6443", "v1.14.7"))
	write(testdocs.MachinesPath, testdocs.Machines(testdocs.Node1, testdocs.Node2))

	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	testkit.NewWorkspaceIn(t, dir, bundle)

	notAfter := func(certPEM []byte) time.Time {
		block, _ := pem.Decode(certPEM)
		if block == nil {
			t.Fatal("no certificate")
		}

		crt, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			t.Fatal(err)
		}

		return crt.NotAfter
	}

	soon := func(at time.Time, ttl time.Duration) bool {
		return at.After(time.Now().Add(ttl-time.Minute)) && at.Before(time.Now().Add(ttl+time.Minute))
	}

	talosOut := filepath.Join(dir, "talosconfig")
	if err := testkit.Run(CmdTalosConfig, "--ttl", "3h", "--out", talosOut); err != nil {
		t.Fatal(err)
	}

	tc, err := clientconfig.Open(talosOut)
	if err != nil {
		t.Fatal(err)
	}

	ctx := tc.Contexts[tc.Context]
	if tc.Context != "test" || len(ctx.Endpoints) != 1 || ctx.Endpoints[0] != "192.0.2.11" || len(ctx.Nodes) != 1 {
		t.Errorf("talosconfig: context %q %+v", tc.Context, ctx)
	}

	if info, _ := os.Stat(talosOut); info.Mode().Perm() != 0o600 {
		t.Errorf("talosconfig mode %v", info.Mode())
	}

	kubeOut := filepath.Join(dir, "kubeconfig")
	if err := testkit.Run(CmdKubeConfig, "--ttl", "3h", "--out", kubeOut); err != nil {
		t.Fatal(err)
	}

	kc, err := clientcmd.LoadFromFile(kubeOut)
	if err != nil {
		t.Fatal(err)
	}

	if kc.Clusters["test"].Server != "https://192.0.2.10:6443" {
		t.Errorf("kubeconfig server %q", kc.Clusters["test"].Server)
	}

	if at := notAfter(kc.AuthInfos["admin@test"].ClientCertificateData); !soon(at, 3*time.Hour) {
		t.Errorf("kubeconfig certificate expires %s", at)
	}

	if err := testkit.Run(CmdKubeConfig, "--ttl", "1000h"); err == nil {
		t.Error("a ttl of 1000h should be refused")
	}
}
