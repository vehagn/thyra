package keys

import (
	"bytes"
	"crypto/ecdsa"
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

	if err := PrivateCA(dir, "", "thyra.lan", "192.0.2.5"); err != nil {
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
	if err := PrivateCA(dir, "", "other.lan"); err != nil {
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
	if err := PrivateCA(dir, "", "thyra.lan"); err != nil {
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
	data, err := ClusterBundle("v1.15.0", false)
	if err != nil || !bytes.Contains(data, []byte("cluster:")) {
		t.Fatalf("%v\n%s", err, data)
	}

	file := filepath.Join(t.TempDir(), "bundle.yaml")
	_ = os.WriteFile(file, data, 0o600)

	if BundleIsPQC(file) {
		t.Fatal("a classic bundle is post-quantum")
	}

	if _, err := ClusterBundle("v1.14.7", true); err == nil {
		t.Fatal("a post-quantum bundle for Talos 1.14")
	}

	data, err = ClusterBundle("v1.15.0-rc.0", true)
	if err != nil {
		t.Fatal(err)
	}

	_ = os.WriteFile(file, data, 0o600)

	if !BundleIsPQC(file) {
		t.Fatal("--pqc made a classic Talos API CA")
	}
}

func TestKeyTypes(t *testing.T) {
	for _, kt := range KeyTypes {
		t.Run(string(kt), func(t *testing.T) {
			dir := t.TempDir()
			if err := PrivateCA(dir, kt, "thyra.lan"); err != nil {
				t.Fatal(err)
			}

			if got := CAKeyType(dir); got != kt {
				t.Fatalf("CA key type %q, want %q", got, kt)
			}

			// A later certificate keeps the CA's curve, whatever is asked for.
			other := ECDSAP256
			if kt == ECDSAP256 {
				other = ECDSAP384
			}

			if err := PrivateCA(dir, other, "thyra.lan"); err != nil {
				t.Fatal(err)
			}

			if got := CAKeyType(dir); got != kt {
				t.Fatalf("CA key type changed to %q", got)
			}

			b, _ := os.ReadFile(filepath.Join(dir, ServerCert))
			blk, _ := pem.Decode(b)

			cert, err := x509.ParseCertificate(blk.Bytes)
			if err != nil {
				t.Fatal(err)
			}

			if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != kt.curve() {
				t.Fatalf("server key is not on the CA's curve")
			}

			// It goes in a kernel argument, next to the token and Thyra's URL.
			ca, _ := os.ReadFile(filepath.Join(dir, CACert))

			v, err := TrustEarly(ca)
			if err != nil {
				t.Fatal(err)
			}

			if len(v) > 1024 {
				t.Fatalf("talos.config.early is %d bytes", len(v))
			}

			t.Logf("talos.config.early: %d bytes", len(v))
		})
	}

	if _, err := ParseKeyType("rsa-4096"); err == nil {
		t.Fatal("rsa-4096 accepted")
	}
}

func TestEnsureCA(t *testing.T) {
	dir := t.TempDir()

	if err := EnsureCA(dir, ECDSAP256); err != nil {
		t.Fatal(err)
	}

	if got := CAKeyType(dir); got != ECDSAP256 {
		t.Fatalf("CA key %s, want %s", got, ECDSAP256)
	}

	// There already: kept, whatever key type is asked for.
	if err := EnsureCA(dir, ECDSAP384); err != nil {
		t.Fatal(err)
	}

	if got := CAKeyType(dir); got != ECDSAP256 {
		t.Errorf("CA key %s after a second EnsureCA, want it kept", got)
	}
}

func TestCheckSignedBy(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()

	if err := PrivateCA(a, "", "192.0.2.5"); err != nil {
		t.Fatal(err)
	}

	if err := PrivateCA(b, "", "192.0.2.5"); err != nil {
		t.Fatal(err)
	}

	caA, _ := os.ReadFile(filepath.Join(a, CACert))
	caB, _ := os.ReadFile(filepath.Join(b, CACert))

	if err := CheckSignedBy(filepath.Join(a, ServerCert), caA); err != nil {
		t.Errorf("its own CA: %v", err)
	}

	if err := CheckSignedBy(filepath.Join(a, ServerCert), caB); err == nil {
		t.Error("another CA's certificate passed")
	}
}
