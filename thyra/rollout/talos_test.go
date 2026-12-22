package rollout

import (
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"slices"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/render"
)

func parseCert(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()

	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("no PEM block")
	}

	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func verify(t *testing.T, leaf *x509.Certificate, caPEM []byte) {
	t.Helper()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("not signed by the bundle's CA: %v", err)
	}

	if left := time.Until(leaf.NotAfter); left > CredentialTTL || left < CredentialTTL-time.Minute {
		t.Errorf("valid for %s, want %s", left, CredentialTTL)
	}
}

func TestAdminCredentials(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := AdminTalosConfig(bundle, []string{"192.0.2.11"})
	if err != nil {
		t.Fatal(err)
	}

	crt, err := base64.StdEncoding.DecodeString(cfg.Contexts["thyra"].Crt)
	if err != nil {
		t.Fatal(err)
	}

	talos := parseCert(t, crt)
	verify(t, talos, bundle.Certs.OS.Crt)

	if !slices.Equal(talos.Subject.Organization, []string{"os:admin"}) {
		t.Errorf("talos roles %v", talos.Subject.Organization)
	}

	kube, err := AdminKubeConfigFor(bundle, "https://192.0.2.10:6443", CredentialTTL)
	if err != nil {
		t.Fatal(err)
	}

	k := parseCert(t, kube.CertData)
	verify(t, k, bundle.Certs.K8s.Crt)

	if k.Subject.CommonName != "thyra" || !slices.Equal(k.Subject.Organization, []string{"system:masters"}) {
		t.Errorf("kube subject %v", k.Subject)
	}
}
