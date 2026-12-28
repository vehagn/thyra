package cluster

import (
	"crypto/tls"
	stdx509 "crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/render"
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

// Thyra's own access comes from the secrets bundle each time: never from .thyra/kubeconfig,
// which is yours and expires after 12 hours, nor from the KUBECONFIG of the shell, which
// may be another cluster's.
func TestAccessFromBundle(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	w := testkit.ClusterRepo(t, bundle, kubeAPI(t, bundle))
	otherCluster(t, w.File(workspace.KubeConfig))

	shell := filepath.Join(t.TempDir(), "shell-kubeconfig")
	otherCluster(t, shell)
	t.Setenv("KUBECONFIG", shell)

	inv, err := render.LoadInventory(w.ClusterDir())
	if err != nil {
		t.Fatal(err)
	}

	runner, cleanup, err := (&Checkout{Workspace: w}).SyncTargets(t.Context(), bundle, inv)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	results := runner.Gates.Check(t.Context(), []gates.Gate{{Name: "nodes", Type: gates.TypeNodes}, {Name: "tuppr", Type: "tuppr"}})
	if !gates.AllOK(results) {
		t.Errorf("%+v", results)
	}
}
