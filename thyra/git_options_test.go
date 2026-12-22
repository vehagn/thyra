package main

import (
	"bytes"
	"crypto/tls"
	stdx509 "crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/state"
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

// noThyraEnv unsets every THYRA_* variable for the test, and puts them back after: what
// applyWorkspace sets included.
func noThyraEnv(t *testing.T) {
	t.Helper()

	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "THYRA_") {
			t.Setenv(k, "")
			os.Unsetenv(k)
		}
	}

	t.Cleanup(func() {
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "THYRA_") {
				os.Unsetenv(k)
			}
		}
	})
}

// clusterRepo is a repository as thyra init leaves it, with the bundle in .thyra/ and the
// cluster at endpoint, and makes it the current folder. It is no git checkout yet.
func clusterRepo(t *testing.T, bundle *secrets.Bundle, endpoint string) *workspace.Workspace {
	t.Helper()

	dir := t.TempDir()

	w, err := workspace.Create(dir, v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{Branch: "main", Path: "machineconfig"},
		Thyra:      v1alpha1.ThyraSpec{URL: "https://192.0.2.5:8443", TLS: v1alpha1.TLSPrivateCA},
	}))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := scaffold.Write(dir, scaffold.Values{
		Name: "test", TalosVersion: "v1.14.7", Arch: "amd64", Endpoint: endpoint,
		EnrolmentURL: w.Context.Spec.Thyra.URL, TalosPath: w.Path(),
	}); err != nil {
		t.Fatal(err)
	}

	data, err := yaml.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
		t.Fatal(err)
	}

	noThyraEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(dir)

	return w
}

// captureUI collects what the commands say on standard error, plain, for the test.
func captureUI(t *testing.T) *bytes.Buffer {
	t.Helper()

	saved := ui

	t.Cleanup(func() { ui = saved })

	var out bytes.Buffer

	ui = &terminal{out: &out, fd: -1}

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

	if err := applyWorkspace(); err != nil {
		t.Fatal(err)
	}

	opts := addGitFlags(flag.NewFlagSet("sync", flag.ContinueOnError))
	if opts.repo != w.Root || opts.secrets != w.File(workspace.SecretsBundle) {
		t.Fatalf("the workspace's settings: %+v", opts)
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	asked := []gates.Gate{{Name: "nodes", Type: gates.TypeNodes}, {Name: "tuppr", Type: gates.TypeTuppr}}

	pass := func(who string, results []state.GateResult) {
		t.Helper()

		if !gates.AllOK(results) {
			t.Errorf("%s: %+v", who, results)
		}
	}

	runner, cleanup, err := opts.syncTargets(t.Context(), bundle, inv)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	pass("a sync", runner.Gates.Check(t.Context(), asked))

	planner := &plan.Planner{}
	if err := opts.checkGates(t.Context(), planner); err != nil {
		t.Fatal(err)
	}

	checker, done, err := planner.Checker(inv)
	if err != nil {
		t.Fatal(err)
	}
	defer done()

	pass("plan", checker.Check(t.Context(), asked))
}

// A kubeconfig that is asked for takes the place of what is minted, and without the bundle
// either the gates say what is missing.
func TestAccessGiven(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++

		failure(w, http.StatusForbidden, "Forbidden")
	}))
	defer srv.Close()

	given := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(given, []byte(kubeconfigFor(srv.URL)), 0o600); err != nil {
		t.Fatal(err)
	}

	w := clusterRepo(t, bundle, "https://192.0.2.10:6443")
	t.Setenv("THYRA_KUBECONFIG", given)

	if err := applyWorkspace(); err != nil {
		t.Fatal(err)
	}

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	nodes := []gates.Gate{{Name: "nodes", Type: gates.TypeNodes}}
	opts := addGitFlags(flag.NewFlagSet("sync", flag.ContinueOnError))

	runner, cleanup, err := opts.syncTargets(t.Context(), bundle, inv)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if res := runner.Gates.Check(t.Context(), nodes); asked != 1 || res[0].OK {
		t.Errorf("--kubeconfig's cluster was asked %d times: %+v", asked, res)
	}

	opts.kubeconfig, opts.secrets = "", ""

	planner := &plan.Planner{}
	if err := opts.checkGates(t.Context(), planner); err != nil {
		t.Fatal(err)
	}

	checker, done, err := planner.Checker(inv)
	if err != nil {
		t.Fatal(err)
	}
	defer done()

	if res := checker.Check(t.Context(), nodes); res[0].OK || !strings.Contains(res[0].Detail, "keys aren't here") {
		t.Errorf("without any access: %+v", res)
	}
}

// plan and status ask the control planes with a certificate that only reads, and lasts
// minutes. Before the first control plane there is nobody to ask.
func TestReadAccess(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	opts := &gitOptions{}

	c, err := opts.talos(t.Context(), bundle, []string{"192.0.2.11"})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	data, err := base64.StdEncoding.DecodeString(c.GetConfigContext().Crt)
	if err != nil {
		t.Fatal(err)
	}

	block, _ := pem.Decode(data)

	crt, err := stdx509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	if got := crt.Subject.Organization; !slices.Equal(got, []string{"os:reader"}) || time.Until(crt.NotAfter) > readTTL {
		t.Errorf("roles %v until %s", got, crt.NotAfter)
	}

	if c, err := opts.talos(t.Context(), bundle, nil); c != nil || err != nil {
		t.Errorf("without a control plane: %v, %v", c, err)
	}
}
