package rollout

import (
	"crypto/tls"
	stdx509 "crypto/x509"
	"encoding/base64"
	"net"
	"testing"
	"time"

	"github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
)

// A post-quantum Talos API: the certificates a sync mints are ML-DSA, and they shake
// hands with a server certificate from the same CA, as apid's is.
func TestPQCAdminCredentials(t *testing.T) {
	contract, err := config.ParseContractFromVersion("v1.15.0")
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := secrets.NewBundle(secrets.NewClock(), contract, secrets.WithPQC(secrets.PQCSupportedPKIs()...))
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := TalosConfig(bundle, []string{"192.0.2.11"}, role.Admin)
	if err != nil {
		t.Fatal(err)
	}

	ctx := cfg.Contexts["thyra"]

	crt, _ := base64.StdEncoding.DecodeString(ctx.Crt)
	key, _ := base64.StdEncoding.DecodeString(ctx.Key)

	leaf := parseCert(t, crt)
	verify(t, leaf, bundle.Certs.OS.Crt)

	if leaf.PublicKeyAlgorithm != stdx509.MLDSA {
		t.Fatalf("client certificate is %v, want ML-DSA", leaf.PublicKeyAlgorithm)
	}

	client, err := tls.X509KeyPair(crt, key)
	if err != nil {
		t.Fatal(err)
	}

	ca, err := x509.NewCertificateAuthorityFromCertificateAndKey(bundle.Certs.OS)
	if err != nil {
		t.Fatal(err)
	}

	kp, err := x509.NewKeyPair(ca,
		x509.CommonName("apid"),
		x509.IPAddresses([]net.IP{net.ParseIP("192.0.2.11")}),
		x509.NotAfter(time.Now().Add(time.Hour)),
		x509.KeyUsage(stdx509.KeyUsageDigitalSignature),
		x509.ExtKeyUsage([]stdx509.ExtKeyUsage{stdx509.ExtKeyUsageServerAuth}),
	)
	if err != nil {
		t.Fatal(err)
	}

	srvPEM := x509.NewCertificateAndKeyFromKeyPair(kp)

	server, err := tls.X509KeyPair(srvPEM.Crt, srvPEM.Key)
	if err != nil {
		t.Fatal(err)
	}

	pool := stdx509.NewCertPool()
	pool.AppendCertsFromPEM(bundle.Certs.OS.Crt)

	a, b := net.Pipe()
	done := make(chan error, 1)

	go func() {
		s := tls.Server(a, &tls.Config{
			Certificates: []tls.Certificate{server},
			ClientCAs:    pool,
			ClientAuth:   tls.RequireAndVerifyClientCert,
			MinVersion:   tls.VersionTLS13,
		})
		done <- s.Handshake()
		s.Close()
	}()

	c := tls.Client(b, &tls.Config{
		Certificates: []tls.Certificate{client},
		RootCAs:      pool,
		ServerName:   "192.0.2.11",
		MinVersion:   tls.VersionTLS13,
	})

	if err := c.Handshake(); err != nil {
		t.Fatalf("client: %v", err)
	}

	if err := <-done; err != nil {
		t.Fatalf("server: %v", err)
	}

	st := c.ConnectionState()
	t.Logf("TLS 1.3, key exchange %v, server key %v", st.CurveID, st.PeerCertificates[0].PublicKeyAlgorithm)
	c.Close()
}
