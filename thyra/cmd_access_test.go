package main

import (
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"

	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"go.yaml.in/yaml/v4"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/vehagn/thyra/thyra/render"
)

// talosconfig and kubeconfig mint the operator's own access from the bundle, for the
// machines listed in talos/, with certificates that expire.
func TestAccessConfigs(t *testing.T) {
	dir := t.TempDir()
	talos := filepath.Join(dir, "talos")

	if err := os.MkdirAll(talos, 0o700); err != nil {
		t.Fatal(err)
	}

	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		return p
	}

	write("talos/cluster.yaml", "name: test\nendpoint: https://192.0.2.10:6443\n")
	write("talos/machines.yaml", "machines:\n"+
		"  - {name: node-1, role: controlplane, uuid: 03000200-0400-0500-0006-000700080001, address: 192.0.2.11}\n"+
		"  - {name: node-2, role: worker, uuid: 03000200-0400-0500-0006-000700080002, address: 192.0.2.12}\n")

	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	data, err := yaml.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	secretsFile := write("secrets.yaml", string(data))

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
	if err := dispatch([]string{"talosconfig", "--talos", talos, "--secrets", secretsFile, "--ttl", "3h", "--out", talosOut}); err != nil {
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
	if err := dispatch([]string{"kubeconfig", "--talos", talos, "--secrets", secretsFile, "--ttl", "3h", "--out", kubeOut}); err != nil {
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

	if err := dispatch([]string{"kubeconfig", "--talos", talos, "--secrets", secretsFile, "--ttl", "1000h"}); err == nil {
		t.Error("a ttl of 1000h should be refused")
	}
}
