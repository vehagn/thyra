package keys

import (
	"bytes"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
)

func TestPrivateCA(t *testing.T) {
	dir := t.TempDir()

	if err := PrivateCA(dir, "thyra.lan", "192.0.2.5"); err != nil {
		t.Fatal(err)
	}

	names, notAfter, err := CertNames(filepath.Join(dir, ServerCert))
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(names, []string{"thyra.lan", "192.0.2.5"}) || notAfter.IsZero() {
		t.Fatalf("names %v, notAfter %v", names, notAfter)
	}

	ca1, _ := os.ReadFile(filepath.Join(dir, CACert))

	// A second run keeps the CA and makes a new server certificate that it verifies.
	if err := PrivateCA(dir, "other.lan"); err != nil {
		t.Fatal(err)
	}

	ca2, _ := os.ReadFile(filepath.Join(dir, CACert))
	if !bytes.Equal(ca1, ca2) {
		t.Fatal("the CA was replaced")
	}

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca2)

	data, _ := os.ReadFile(filepath.Join(dir, ServerCert))
	b, _ := pem.Decode(data)

	cert, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: "other.lan"}); err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{CAKey, ServerKey} {
		if st, _ := os.Stat(filepath.Join(dir, f)); st.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v", f, st.Mode().Perm())
		}
	}
}

func TestTrustEarly(t *testing.T) {
	dir := t.TempDir()
	if err := PrivateCA(dir, "thyra.lan"); err != nil {
		t.Fatal(err)
	}

	ca, _ := os.ReadFile(filepath.Join(dir, CACert))

	v, err := TrustEarly(ca)
	if err != nil {
		t.Fatal(err)
	}

	raw, err := base64.StdEncoding.DecodeString(v)
	if err != nil {
		t.Fatal(err)
	}

	dec, _ := zstd.NewReader(nil)

	doc, err := dec.DecodeAll(raw, nil)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := configloader.NewFromBytes(doc); err != nil {
		t.Fatalf("not a Talos document: %v\n%s", err, doc)
	}

	if !strings.Contains(string(doc), strings.Split(string(ca), "\n")[1]) {
		t.Fatalf("the CA is not in it:\n%s", doc)
	}

	// A kernel argument has to stay short.
	if len(v) > 1024 {
		t.Errorf("%d bytes", len(v))
	}
}

func TestSecureBootKeys(t *testing.T) {
	dir := t.TempDir()

	if err := SecureBootKeys(dir, "Test"); err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{UKISigningKey, UKISigningCert, PCRSigningKey} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil || !bytes.HasPrefix(data, []byte("-----BEGIN ")) {
			t.Fatalf("%s: %v", f, err)
		}
	}

	if err := SecureBootKeys(dir, "Test"); err == nil {
		t.Fatal("keys were replaced")
	}
}

func TestClusterBundle(t *testing.T) {
	data, err := ClusterBundle("v1.14.7")
	if err != nil || !bytes.Contains(data, []byte("cluster:")) {
		t.Fatalf("%v\n%s", err, data)
	}
}
