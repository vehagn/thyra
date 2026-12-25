package keys

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Files of an image signing key folder.
const (
	ImageSigningKey = "image-signing-key.pem"
	// ImageSigningPub is the public half, under the name cosign gives it: what checks the
	// signatures (cosign verify --key, zot, a Talos ImageVerificationConfig).
	ImageSigningPub = "cosign.pub"
)

// EnsureImageSigningKey is the key in dir that signs container images, made when there is
// none; made says so. It is ECDSA P-256, as cosign's own keys are: every verifier of
// cosign signatures takes it, and what they sign is a SHA-256 digest anyway.
func EnsureImageSigningKey(dir string) (key *ecdsa.PrivateKey, made bool, err error) {
	path := filepath.Join(dir, ImageSigningKey)

	data, err := os.ReadFile(path)

	switch {
	case err == nil:
		defer clear(data)

		block, _ := pem.Decode(data)
		if block == nil {
			return nil, false, fmt.Errorf("%s: not a PEM file", path)
		}

		k, err := parseKey(block)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", path, err)
		}

		ec, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, false, fmt.Errorf("%s: want an ECDSA key", path)
		}

		key = ec
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, false, err
		}

		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return nil, false, err
		}

		if err := writePEM(path, key); err != nil {
			return nil, false, err
		}

		made = true
	default:
		return nil, false, err
	}

	pub, err := PublicKeyPEM(&key.PublicKey)
	if err != nil {
		return nil, false, err
	}

	// It follows from the key, and may be missing from a backup. In the cluster, the folder is
	// read-only.
	if old, err := os.ReadFile(filepath.Join(dir, ImageSigningPub)); err != nil || !bytes.Equal(old, pub) {
		if err := writeFile(filepath.Join(dir, ImageSigningPub), pub); err != nil {
			return nil, false, err
		}
	}

	return key, made, nil
}

// PublicKeyPEM is a public key as PEM, the way cosign and Talos read one.
func PublicKeyPEM(pub *ecdsa.PublicKey) ([]byte, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, err
	}

	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}
