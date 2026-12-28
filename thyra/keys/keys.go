// Package keys makes the keys and certificates a cluster needs, in Go, so setting one up
// needs neither talosctl nor openssl: the Talos secrets bundle, a private CA for Thyra,
// and Secure Boot signing keys.
package keys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	sidero "github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"
)

// ClusterBundle is a new Talos secrets bundle for a Talos version, as YAML, the way
// `talosctl gen secrets` writes it. With pqc the Talos API's CA is post-quantum (ML-DSA),
// as `talosctl gen secrets --with-pqc` makes it: Talos 1.15 and later, and only the Talos
// API, since etcd and Kubernetes can't use ML-DSA yet.
func ClusterBundle(talosVersion string, pqc bool) ([]byte, error) {
	contract, err := config.ParseContractFromVersion(talosVersion)
	if err != nil {
		return nil, fmt.Errorf("talos version %q: %w", talosVersion, err)
	}

	var opts []secrets.Option
	if pqc {
		if !contract.PQCSupported() {
			return nil, fmt.Errorf("a post-quantum Talos API needs Talos v1.15 or later, not %s", talosVersion)
		}

		opts = append(opts, secrets.WithPQC(secrets.PQCSupportedPKIs()...))
	}

	bundle, err := secrets.NewBundle(secrets.NewClock(), contract, opts...)
	if err != nil {
		return nil, err
	}

	return yaml.Marshal(bundle)
}

// Files of a private CA folder.
const (
	CACert     = "ca.crt"
	CAKey      = "ca.key"
	ServerCert = "server.crt"
	ServerKey  = "server.key"
)

// Validity of the private CA and of the server certificates it signs. 397 days is the
// longest a browser accepts.
const (
	CAValidity     = 10 * 365 * 24 * time.Hour
	ServerValidity = 397 * 24 * time.Hour
)

// KeyType is the key a new private CA gets; the certificates it signs get the same
// curve. ECDSA only: it keeps the CA small enough to carry in a kernel argument
// (TrustEarly), which an RSA or ML-DSA CA is not.
type KeyType string

const (
	ECDSAP256 KeyType = "ecdsa-p256"
	ECDSAP384 KeyType = "ecdsa-p384"

	// DefaultKeyType is what Talos 1.15 makes its own CAs with.
	DefaultKeyType = ECDSAP384
)

// KeyTypes are the key types a private CA can have.
var KeyTypes = []KeyType{ECDSAP256, ECDSAP384}

// ParseKeyType reads a key type; empty is the default.
func ParseKeyType(s string) (KeyType, error) {
	if s == "" {
		return DefaultKeyType, nil
	}

	for _, k := range KeyTypes {
		if string(k) == s {
			return k, nil
		}
	}

	return "", fmt.Errorf("the key type has to be ecdsa-p256 or ecdsa-p384, not %q", s)
}

func (k KeyType) curve() elliptic.Curve {
	if k == ECDSAP256 {
		return elliptic.P256()
	}

	return elliptic.P384()
}

// PQCSupported reports whether Talos at version can have a post-quantum Talos API.
func PQCSupported(talosVersion string) bool {
	contract, err := config.ParseContractFromVersion(talosVersion)

	return err == nil && contract.PQCSupported()
}

// BundleIsPQC reports whether the secrets bundle in file has a post-quantum Talos API CA.
func BundleIsPQC(file string) bool {
	bundle, err := secrets.LoadBundle(file)
	if err != nil {
		return false
	}

	crt, err := bundle.Certs.OS.GetCert()

	return err == nil && secrets.IsPQC(crt)
}

// CAKeyType is the key type of the CA in dir, or "" when there is none.
func CAKeyType(dir string) KeyType {
	_, key, err := loadCA(dir)
	if err != nil {
		return ""
	}

	if key.Curve == elliptic.P256() {
		return ECDSAP256
	}

	return ECDSAP384
}

// PrivateCA makes Thyra's certificate from a CA of your own, in dir: the CA once, with a
// key of type kt (kept while dir/ca.crt exists), and a fresh server certificate for
// names (DNS names or IP addresses) every time.
func PrivateCA(dir string, kt KeyType, names ...string) error {
	return IssueCert(dir, dir, kt, names...)
}

// IssueCert makes the CA in caDir once (kept while caDir/ca.crt exists, with a key of
// type kt) and a fresh server certificate for names in outDir, as server.crt and
// server.key, on the CA's curve: Thyra's own in the CA's folder, others (a registry
// cache) in theirs.
func IssueCert(caDir, outDir string, kt KeyType, names ...string) error {
	if len(names) == 0 {
		return errors.New("we need a DNS name or an IP address for the server")
	}

	for _, d := range []string{caDir, outDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}

	caCert, caKey, err := loadCA(caDir)
	if errors.Is(err, os.ErrNotExist) {
		caCert, caKey, err = newCA(caDir, kt)
	}

	if err != nil {
		return err
	}

	tmpl := &x509.Certificate{
		Subject:     pkix.Name{CommonName: names[0]},
		NotAfter:    time.Now().Add(ServerValidity),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}

	for _, n := range names {
		if ip := net.ParseIP(n); ip != nil {
			tmpl.IPAddresses = append(tmpl.IPAddresses, ip)
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, n)
		}
	}

	_, _, err = issue(tmpl, caCert, caKey, caKey.Curve, filepath.Join(outDir, ServerCert), filepath.Join(outDir, ServerKey))

	return err
}

// EnsureCA makes the private CA in dir, with a kt key (empty: DefaultKeyType), unless
// it is there already.
func EnsureCA(dir string, kt KeyType) error {
	if _, _, err := loadCA(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	_, _, err := newCA(dir, kt)

	return err
}

func newCA(dir string, kt KeyType) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	if kt == "" {
		kt = DefaultKeyType
	}

	tmpl := &x509.Certificate{
		Subject:        pkix.Name{CommonName: "Thyra private CA"},
		NotAfter:       time.Now().Add(CAValidity),
		KeyUsage:       x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		IsCA:           true,
		MaxPathLenZero: true,
	}

	return issue(tmpl, nil, nil, kt.curve(), filepath.Join(dir, CACert), filepath.Join(dir, CAKey))
}

// issue makes a key, and its certificate from tmpl, and writes both. Without a CA it signs
// itself.
func issue(tmpl, ca *x509.Certificate, caKey *ecdsa.PrivateKey, curve elliptic.Curve, certFile, keyFile string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		return nil, nil, err
	}

	if ca == nil {
		ca, caKey = tmpl, key
	}

	tmpl.SerialNumber, tmpl.NotBefore, tmpl.BasicConstraintsValid = serial(), time.Now().Add(-time.Minute), true

	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}

	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}

	if err := writePEM(keyFile, key); err != nil {
		return nil, nil, err
	}

	return cert, key, writeFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func loadCA(dir string) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cert, err := readCert(filepath.Join(dir, CACert))
	if err != nil {
		return nil, nil, err
	}

	keyPEM, err := os.ReadFile(filepath.Join(dir, CAKey))
	if err != nil {
		return nil, nil, err
	}

	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, nil, fmt.Errorf("%s: no PEM key", filepath.Join(dir, CAKey))
	}

	anyKey, err := parseKey(kb)
	if err != nil {
		return nil, nil, err
	}

	key, ok := anyKey.(*ecdsa.PrivateKey)
	if !ok {
		return nil, nil, fmt.Errorf("%s: the CA key is not ECDSA", dir)
	}

	return cert, key, nil
}

func parseKey(b *pem.Block) (any, error) {
	if k, err := x509.ParsePKCS8PrivateKey(b.Bytes); err == nil {
		return k, nil
	}

	return x509.ParseECPrivateKey(b.Bytes)
}

func readCert(file string) (*x509.Certificate, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}

	b, _ := pem.Decode(data)
	if b == nil {
		return nil, fmt.Errorf("%s: no PEM certificate", file)
	}

	return x509.ParseCertificate(b.Bytes)
}

// CheckSignedBy checks that the certificate in certFile is signed by the CA in caPEM.
func CheckSignedBy(certFile string, caPEM []byte) error {
	cert, err := readCert(certFile)
	if err != nil {
		return err
	}

	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return errors.New("no CA certificate")
	}

	_, err = cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})

	return err
}

// CertNames are the DNS names and IP addresses a certificate file is for.
func CertNames(path string) ([]string, time.Time, error) {
	cert, err := readCert(path)
	if err != nil {
		return nil, time.Time{}, err
	}

	names := append([]string{}, cert.DNSNames...)
	for _, ip := range cert.IPAddresses {
		names = append(names, ip.String())
	}

	return names, cert.NotAfter, nil
}

func serial() *big.Int {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		panic(err)
	}

	return n
}

func writePEM(path string, key *ecdsa.PrivateKey) error {
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}

	return writeFile(path, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
}

func writeFile(path string, data []byte) error {
	_ = os.Remove(path)

	return os.WriteFile(path, data, 0o600)
}

// Files of a Secure Boot keys folder, named as the Talos imager expects them in
// /secureboot.
const (
	UKISigningKey  = "uki-signing-key.pem"
	UKISigningCert = "uki-signing-cert.pem"
	PCRSigningKey  = "pcr-signing-key.pem"
)

// SecureBootKeys makes the keys `talosctl gen secureboot uki` and `pcr` make: an RSA-4096
// certificate that signs boot images (and is enrolled in the firmware), and an RSA-2048
// key that signs the TPM PCR policy. It refuses to replace keys that exist, since
// machines that enrolled them boot nothing else.
func SecureBootKeys(dir, commonName string) error {
	if _, err := os.Stat(filepath.Join(dir, UKISigningKey)); err == nil {
		return fmt.Errorf("%s already has keys, and we don't overwrite them, since machines that have enrolled them only boot what they've signed", dir)
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	now := time.Now()

	uki, err := sidero.NewSelfSignedCertificateAuthority(sidero.RSA(true), sidero.Bits(4096),
		sidero.CommonName(commonName), sidero.Organization(commonName),
		sidero.NotBefore(now), sidero.NotAfter(now.Add(secrets.CAValidityTime)))
	if err != nil {
		return err
	}

	pcr, err := sidero.NewSelfSignedCertificateAuthority(sidero.RSA(true), sidero.Bits(2048),
		sidero.CommonName("dummy"), sidero.Organization("dummy"),
		sidero.NotBefore(now), sidero.NotAfter(now.Add(secrets.CAValidityTime)))
	if err != nil {
		return err
	}

	for name, data := range map[string][]byte{
		UKISigningCert: uki.CrtPEM,
		UKISigningKey:  uki.KeyPEM,
		PCRSigningKey:  pcr.KeyPEM,
	} {
		if err := writeFile(filepath.Join(dir, name), data); err != nil {
			return err
		}
	}

	return nil
}

// TrustEarly is the value of a talos.config.early kernel argument that makes Talos trust
// the CA in caPEM before it fetches talos.config: a TrustedRootsConfig, zstd-compressed
// and base64-encoded.
func TrustEarly(caPEM []byte) (string, error) {
	var doc bytes.Buffer

	doc.WriteString("apiVersion: v1alpha1\nkind: TrustedRootsConfig\nname: thyra-ca\ncertificates: |\n")

	for line := range strings.Lines(strings.TrimRight(string(caPEM), "\n") + "\n") {
		doc.WriteString("  " + line)
	}

	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBestCompression))
	if err != nil {
		return "", err
	}

	return base64.StdEncoding.EncodeToString(enc.EncodeAll(doc.Bytes(), nil)), nil
}

// CheckServerCert refuses a private CA's server certificate that is not for the URL's
// host, so that no boot medium points at a Thyra that can't answer it. A missing
// certificate is left alone: Thyra may run elsewhere.
func CheckServerCert(certFile, rawURL string) error {
	names, notAfter, err := CertNames(certFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	u, _ := url.Parse(rawURL)
	if !slices.Contains(names, u.Hostname()) {
		return fmt.Errorf("%s is for %s, not %s. Run thyra ca %s to create a new one", certFile, strings.Join(names, ", "), u.Hostname(), u.Hostname())
	}

	if time.Until(notAfter) < 0 {
		return fmt.Errorf("%s expired on %s. Run thyra ca to create a new one", certFile, notAfter.Format(time.DateOnly))
	}

	return nil
}
