package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// cmdZotCluster configures the registry cache in the cluster: zot's chart for Flux (or
// helm), its Secret in the cluster, and the machines' mirrors at its address. thyra writes
// the config; Flux (or helm) runs zot.
func cmdZotCluster(args []string) error {
	fs := flag.NewFlagSet("zot cluster", flag.ContinueOnError)
	address := fs.String("address", "", "the LoadBalancer address the machines will reach zot at, IP or IP:port (port "+zot.DefaultPort+")")
	storageClass := fs.String("storage-class", "", "a storage class for keeping the cache on a volume (default: none, so a new pod starts with an empty cache)")
	size := fs.String("size", "20Gi", "the volume's size, with --storage-class")
	out := fs.String("out", "", "folder for the manifests (default: clusters/<name>/zot when Flux syncs clusters/<name>, else deploy/zot)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if *address == "" {
		return errors.New("we need the LoadBalancer IP that the machines will reach zot at, e.g. --address 192.0.2.50")
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		return err
	}

	section("Registry cache in the cluster")

	addr, err := configureZot(w, *address, nil)
	if err != nil {
		return err
	}

	c := zot.InCluster{Address: addr, StorageClass: *storageClass, Size: *size}

	dir := *out
	if dir == "" {
		dir = filepath.Join("deploy", "zot")

		if st, err := os.Stat(filepath.Join(w.Root, "clusters", inv.Cluster.Name)); err == nil && st.IsDir() {
			dir = filepath.Join("clusters", inv.Cluster.Name, "zot")
		}
	}

	flux := installed(w).has("flux") ||
		filepath.Base(filepath.Dir(dir)) == inv.Cluster.Name

	var file string

	var data []byte

	if flux {
		file = filepath.Join(dir, "zot.yaml")
		if data, err = c.FluxManifests(); err != nil {
			return err
		}
	} else {
		file = filepath.Join(dir, "values.yaml")
		if data, err = c.ValuesFile(); err != nil {
			return err
		}
	}

	if err := os.MkdirAll(filepath.Join(w.Root, dir), 0o755); err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(w.Root, file), data, 0o644); err != nil {
		return err
	}

	if flux {
		item(file, "zot's chart and a HelmRelease, for Flux")
	} else {
		item(file, "the values for zot's chart. Install it with helm upgrade --install zot "+zot.Chart+" --version "+zot.ChartVersion+" -n "+zot.Namespace+" -f "+file)
	}

	if err := applyZotSecret(w, inv); err != nil {
		warnf("Couldn't put the Secret %s/%s in the cluster (%v)", zot.Namespace, zot.SecretName, err)
		hintf("Once the cluster answers, run %s again", code("thyra zot cluster --address "+*address))
	} else {
		okf("Created the Secret %s/%s in the cluster, with the config, logins, and certificate for zot", zot.Namespace, zot.SecretName)
	}

	box("Next",
		"Start by committing and pushing "+file+" and "+filepath.Join(w.Path(), "common", mirrorsFile)+".",
		"Once `thyra zot status` says that zot answers at "+addr+", run `thyra sync` to make the machines use it.",
		"If you build your own installer, you also have to push it there with `thyra talos installer`.",
		"Lastly, you can stop the zot on this computer with `thyra zot down`.",
	)

	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// applyZotSecret creates or updates the Secret with .thyra/zot's files, with a cluster
// admin minted from the bundle for the occasion.
func applyZotSecret(w *workspace.Workspace, inv *render.Inventory) error {
	bundle, err := secrets.LoadBundle(w.File(workspace.SecretsBundle))
	if err != nil {
		return err
	}

	kube, err := adminKube(bundle, inv)
	if err != nil {
		return err
	}

	data := map[string][]byte{}

	for _, f := range []string{zot.ConfigFile, zot.Htpasswd, zot.Credentials, zot.CertFile, zot.KeyFile} {
		b, err := os.ReadFile(w.File(workspace.ZotDir, f))
		if err != nil {
			return err
		}

		data[f] = b
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: zot.Namespace}}
	if _, err := kube.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: zot.SecretName, Namespace: zot.Namespace,
			Labels: map[string]string{"app.kubernetes.io/managed-by": "thyra"}},
		Data: data,
	}

	api := kube.CoreV1().Secrets(zot.Namespace)

	if _, err := api.Create(ctx, secret, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return err
		}

		if _, err := api.Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update: %w", err)
		}
	}

	return nil
}
