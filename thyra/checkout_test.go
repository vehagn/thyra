package main

import (
	"bytes"
	"crypto/tls"
	stdx509 "crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/gittest"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// kubeAPI is a Kubernetes API with one Ready node and no tuppr, for whoever has a client
// certificate from the bundle's CA that hasn't expired; everyone else is unauthorised.
func kubeAPI(t *testing.T, bundle *secrets.Bundle) string {
	t.Helper()

	ca, err := x509.NewCertificateAuthorityFromCertificateAndKey(bundle.Certs.K8s)
	if err != nil {
		t.Fatal(err)
	}

	kp, err := x509.NewKeyPair(ca, x509.CommonName("kube-apiserver"), x509.IPAddresses([]net.IP{net.ParseIP("127.0.0.1")}),
		x509.NotAfter(time.Now().Add(time.Hour)), x509.KeyUsage(stdx509.KeyUsageDigitalSignature),
		x509.ExtKeyUsage([]stdx509.ExtKeyUsage{stdx509.ExtKeyUsageServerAuth}))
	if err != nil {
		t.Fatal(err)
	}

	pair := x509.NewCertificateAndKeyFromKeyPair(kp)

	crt, err := tls.X509KeyPair(pair.Crt, pair.Key)
	if err != nil {
		t.Fatal(err)
	}

	pool := stdx509.NewCertPool()
	pool.AppendCertsFromPEM(bundle.Certs.K8s.Crt)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if len(r.TLS.PeerCertificates) == 0 {
			failure(w, http.StatusUnauthorized, "Unauthorized")

			return
		}

		if _, err := r.TLS.PeerCertificates[0].Verify(stdx509.VerifyOptions{
			Roots: pool, KeyUsages: []stdx509.ExtKeyUsage{stdx509.ExtKeyUsageClientAuth},
		}); err != nil {
			failure(w, http.StatusUnauthorized, "Unauthorized")

			return
		}

		switch {
		case r.URL.Path != "/api/v1/nodes":
			failure(w, http.StatusNotFound, "NotFound")
		case r.URL.Query().Get("labelSelector") != "":
			fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","items":[]}`)
		default:
			fmt.Fprint(w, `{"kind":"NodeList","apiVersion":"v1","items":[{"metadata":{"name":"node-1"},"status":{"conditions":[{"type":"Ready","status":"True"}]}}]}`)
		}
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{crt}, ClientAuth: tls.RequestClientCert}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	return srv.URL
}

func failure(w http.ResponseWriter, code int, reason string) {
	w.WriteHeader(code)
	fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","message":%[1]q,"reason":%[1]q,"code":%d}`, reason, code)
}

// otherCluster is a kubeconfig for a cluster that isn't this one: being asked fails the test.
func otherCluster(t *testing.T, file string) {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("%s: its cluster was asked %s %s", filepath.Base(file), r.Method, r.URL.Path)
		failure(w, http.StatusNotFound, "NotFound")
	}))
	t.Cleanup(srv.Close)

	if err := workspace.WritePrivate(file, []byte(kubeconfigFor(srv.URL))); err != nil {
		t.Fatal(err)
	}
}

func kubeconfigFor(server string) string {
	return "apiVersion: v1\nkind: Config\ncurrent-context: it\nclusters:\n- name: it\n  cluster: {server: " + server +
		"}\ncontexts:\n- name: it\n  context: {cluster: it, user: it}\nusers:\n- name: it\n  user: {}\n"
}

// clusterRepo is a repository as thyra init leaves it, with the bundle in .thyra/ and the
// cluster at endpoint, and makes it the current folder. It is no git checkout yet.
func clusterRepo(t *testing.T, bundle *secrets.Bundle, endpoint string) *workspace.Workspace {
	t.Helper()

	w := workspaceIn(t, t.TempDir(), bundle)

	if _, err := scaffold.Write(w.Root, scaffold.Values{
		Name: "test", TalosVersion: "v1.14.7", Arch: "amd64", Endpoint: endpoint,
		EnrolmentURL: w.Context.Spec.Thyra.URL, TalosPath: w.Path(),
	}); err != nil {
		t.Fatal(err)
	}

	return w
}

// workspaceIn puts the bundle in a .thyra/ in dir, and makes dir the current folder.
func workspaceIn(t *testing.T, dir string, bundle *secrets.Bundle) *workspace.Workspace {
	t.Helper()

	w, err := workspace.Create(dir, v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{Branch: "main", Path: "machineconfig"},
		Thyra:      v1alpha1.ThyraSpec{URL: "https://192.0.2.5:8443"},
	}))
	if err != nil {
		t.Fatal(err)
	}

	data, err := yaml.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(dir)

	return w
}

// captureUI collects what the commands say on standard error, plain, for the test.
func captureUI(t *testing.T) *bytes.Buffer {
	t.Helper()

	var out bytes.Buffer

	t.Cleanup(ui.Capture(&out))

	return &out
}

// Thyra's own access comes from the secrets bundle each time: never from .thyra/kubeconfig,
// which is yours and expires after 12 hours, nor from the KUBECONFIG of the shell, which
// may be another cluster's.
func TestAccessFromBundle(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	w := clusterRepo(t, bundle, kubeAPI(t, bundle))
	otherCluster(t, w.File(workspace.KubeConfig))

	shell := filepath.Join(t.TempDir(), "shell-kubeconfig")
	otherCluster(t, shell)
	t.Setenv("KUBECONFIG", shell)

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	runner, cleanup, err := (&checkout{w: w}).syncTargets(t.Context(), bundle, inv)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := runner.Gates.Check(t.Context(), []gates.Gate{{Name: "nodes", Type: gates.TypeNodes}, {Name: "tuppr", Type: "tuppr"}})
	if !gates.AllOK(results) {
		t.Errorf("%+v", results)
	}
}

// What the machines need that isn't in git is a login for a registry. Any other document beside
// the logins is refused.
func TestReadRegistryAuth(t *testing.T) {
	w := workspaceIn(t, t.TempDir(), &secrets.Bundle{})

	if docs, err := readRegistryAuth(w); err != nil || len(docs) != 0 {
		t.Fatalf("without logins: %v, %v", docs, err)
	}

	write := func(data string) {
		if err := workspace.WritePrivate(w.File(workspace.RegistryAuth), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}

	write("apiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: me\npassword: s3cret\n")

	if docs, err := readRegistryAuth(w); err != nil || len(docs) != 1 || !strings.Contains(string(docs[0].Data), "s3cret") {
		t.Fatalf("docs %v, err %v", docs, err)
	}

	write("apiVersion: v1alpha1\nkind: SysctlConfig\nparams: {a: b}\n")

	if _, err := readRegistryAuth(w); err == nil {
		t.Error("took a SysctlConfig")
	}
}

// Neither thyra init nor thyra restore writes keys through a link that a clone came with.
func TestKeysNotThroughLink(t *testing.T) {
	captureUI(t)
	t.Setenv("HOME", t.TempDir())

	r := gittest.New(t, "sha256")
	r.Commit("a trap", map[string]string{".gitignore": ".thyra\n", "shared/readme": "for all\n"})

	if err := os.Symlink("shared", filepath.Join(r.Dir, workspace.DirName)); err != nil {
		t.Fatal(err)
	}

	if err := dispatch([]string{"init", r.Dir, "--yes", "--thyra-url", "https://192.0.2.5:8443"}); err == nil || !strings.Contains(err.Error(), "has to be a folder") {
		t.Errorf("init: %v", err)
	}

	t.Chdir(r.Dir)

	backup := filepath.Join(t.TempDir(), "backup.age")
	if err := os.WriteFile(backup, []byte("age"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := dispatch([]string{"restore", backup}); err == nil || !strings.Contains(err.Error(), "has to be a folder") {
		t.Errorf("restore: %v", err)
	}

	if files := filesIn(t, filepath.Join(r.Dir, "shared")); len(files) != 1 {
		t.Errorf("shared/ has %v", sortedKeys(files))
	}
}
