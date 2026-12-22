package render

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

// Documents of a machine's own: the network that a waiting machine tries, and what it may not
// have before its disk is settled.
const (
	networkDocs = `- apiVersion: v1alpha1
  kind: LinkAliasConfig
  name: lan
  selector:
    match: mac(link.permanent_addr) == "02:00:00:00:00:01"
- apiVersion: v1alpha1
  kind: LinkConfig
  name: lan
  addresses:
    - address: 192.0.2.21/24
  routes:
    - gateway: 192.0.2.1
- apiVersion: v1alpha1
  kind: ResolverConfig
  nameservers:
    - address: 192.0.2.53
`
	diskDocs = `- apiVersion: v1alpha1
  kind: VolumeConfig
  name: EPHEMERAL
  provisioning:
    diskSelector:
      match: disk.transport == "sata"
    minSize: 10GB
- apiVersion: v1alpha1
  kind: UserVolumeConfig
  name: data
  provisioning:
    diskSelector:
      match: disk.transport == "sata"
    minSize: 10GB
- apiVersion: v1alpha1
  kind: RAIDArrayConfig
  name: mirror
  level: raid1
  provisioning:
    volumeSelector:
      match: disk.transport == "sata"
- apiVersion: v1alpha1
  kind: WatchdogTimerConfig
  device: /dev/watchdog0
`
	// Talos takes a virtual IP on a control plane only.
	vipDoc = `- apiVersion: v1alpha1
  kind: Layer2VIPConfig
  name: 192.0.2.10
  link: lan
`
)

// TestWaiting: a machine that waits has nothing that touches a disk or opens the cluster, and
// the network part of its own config only to try it. It signs its own API certificate, worker
// or not.
func TestWaiting(t *testing.T) {
	for role, patches := range map[string]string{
		RoleControlPlane: networkDocs + diskDocs + vipDoc,
		RoleWorker:       networkDocs + diskDocs,
	} {
		t.Run(role, func(t *testing.T) {
			dir := t.TempDir()
			copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))
			write(t, dir, "cluster.yaml", testdocs.Cluster("https://192.0.2.10:6443", talosVersion))
			write(t, dir, "machines/node-1.yaml", testdocs.Machines(testdocs.M{Name: "node-1", Role: role, UUID: "u1", Patches: patches}))

			inv, err := LoadInventory(dir)
			if err != nil {
				t.Fatal(err)
			}

			m, _ := inv.Machine("node-1")

			r := newRenderer(t, dir)

			r.SecretDocs, err = ParseSecretDocuments("auth", []byte("apiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: me\npassword: s3cret\n"))
			if err != nil {
				t.Fatal(err)
			}

			// What it becomes. Whatever may not be in the config it waits with has to be in
			// this one, or the test shows nothing.
			installed, err := r.Machine(inv.Cluster, m)
			if err != nil {
				t.Fatal(err)
			}

			never := secretsOf(r.Secrets, role)
			never["a disk of its own choice"] = "disk.transport"

			for _, kind := range []string{"UserVolumeConfig", "RAIDArrayConfig", "WatchdogTimerConfig", "RegistryAuthConfig"} {
				never["a "+kind] = "kind: " + kind + "\n"
			}

			if role == RoleControlPlane {
				never["a virtual IP"] = "kind: Layer2VIPConfig\n"
			}

			waiting := *r
			if waiting.Secrets, err = ThrowawaySecrets(talosVersion); err != nil {
				t.Fatal(err)
			}

			bare, err := waiting.Waiting(inv.Cluster, m, false)
			if err != nil {
				t.Fatal(err)
			}

			res, err := waiting.Waiting(inv.Cluster, m, true)
			if err != nil {
				t.Fatal(err)
			}

			for what, text := range never {
				if text == "" || !strings.Contains(string(installed.Config), text) {
					t.Fatalf("the machine's own config has no %s", what)
				}

				if strings.Contains(string(res.Config), text) || strings.Contains(string(bare.Config), text) {
					t.Errorf("a waiting machine has %s", what)
				}
			}

			cfg := load(t, bare.Config)

			if got := cfg.Machine().Type(); got != machine.TypeControlPlane {
				t.Errorf("type %s: only a control plane signs its own API certificate", got)
			}

			if got := cfg.UnattendedInstallConfig().VolumeSelector().String(); got != "false" {
				t.Errorf("it installs where %s, want nowhere", got)
			}

			if got := cfg.NetworkHostnameConfig().Hostname(); got != "node-1" {
				t.Errorf("hostname %q", got)
			}

			if got := cfg.NetworkTimeSyncConfig().Servers(); !slices.Equal(got, []string{"time.cloudflare.com"}) {
				t.Errorf("time servers %v", got)
			}

			if !cfg.RunDefaultDHCPOperators() {
				t.Error("it doesn't run DHCP on every link")
			}

			for want, always := range map[string]bool{"kind: LinkAliasConfig": true, "kind: ResolverConfig": true, "kind: LinkConfig": false, "192.0.2.21/24": false} {
				if !strings.Contains(string(res.Config), want) || strings.Contains(string(bare.Config), want) != always {
					t.Errorf("%q: want it in the network to try, and before that: %t", want, always)
				}
			}
		})
	}
}

// secretsOf is what of a bundle is in the config of a machine with role, as it is there:
// whole, or a line of its PEM.
func secretsOf(b *secrets.Bundle, role string) map[string]string {
	line := func(pem []byte) string { return strings.Split(string(pem), "\n")[1] }

	out := map[string]string{
		"the machine token":   b.TrustdInfo.Token,
		"the bootstrap token": b.Secrets.BootstrapToken,
		"the cluster's ID":    b.Cluster.ID,
		"the cluster secret":  b.Cluster.Secret,
		"the Talos CA":        base64.StdEncoding.EncodeToString(b.Certs.OS.Crt),
		"the Kubernetes CA":   line(b.Certs.K8s.Crt),
	}

	if role == RoleControlPlane {
		out["the Talos CA's key"] = base64.StdEncoding.EncodeToString(b.Certs.OS.Key)
		out["the etcd CA's key"] = base64.StdEncoding.EncodeToString(b.Certs.Etcd.Key)
		out["the Kubernetes CA's key"] = line(b.Certs.K8s.Key)
		out["the service account key"] = line(b.Certs.K8sServiceAccount.Key)
		out["the encryption key"] = b.Secrets.SecretboxEncryptionSecret
	}

	return out
}

// TestWaitingOldWays: the network may be in the v1alpha1 document. An install there can't
// wait, so it is refused before a machine gets any config.
func TestWaitingOldWays(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join(repoTalos, "common"), filepath.Join(dir, "common"))
	write(t, dir, "controlplane/network.yaml", `machine:
  network:
    interfaces:
      - interface: eth0
        addresses: [192.0.2.21/24]
        vip:
          ip: 192.0.2.10
        vlans:
          - vlanId: 7
            addresses: [198.51.100.21/24]
            vip:
              ip: 198.51.100.10
`)

	r := newRenderer(t, dir)
	cluster, m := Cluster{Name: "test", Endpoint: "https://192.0.2.10:6443"}, Machine{Name: "node-1", Role: RoleControlPlane, UUID: "u1"}

	bare, err := r.Waiting(cluster, m, false)
	if err != nil {
		t.Fatal(err)
	}

	res, err := r.Waiting(cluster, m, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"192.0.2.21/24", "198.51.100.21/24"} {
		if !strings.Contains(string(res.Config), want) || strings.Contains(string(bare.Config), want) {
			t.Errorf("address %s: want it only in the network to try", want)
		}
	}

	if strings.Contains(string(res.Config), "vip:") {
		t.Errorf("a waiting machine has a virtual IP:\n%s", res.Config)
	}

	if err := os.Remove(filepath.Join(dir, "common/install.yaml")); err != nil {
		t.Fatal(err)
	}

	write(t, dir, "common/install.yaml", "machine:\n  install:\n    disk: /dev/sda\n    image: factory.talos.dev/metal-installer/x:v1.14.7\n")

	if _, err := r.Waiting(cluster, m, false); !errors.Is(err, ErrNoUnattendedInstall) {
		t.Errorf("err %v", err)
	}
}
