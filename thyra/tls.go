package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync/atomic"
	"time"
)

// certSource keeps the current certificate and swaps it in place on renewal or reload.
type certSource struct {
	cert atomic.Pointer[tls.Certificate]
}

func (c *certSource) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := c.cert.Load()
	if cert == nil {
		return nil, errors.New("no certificate yet")
	}

	return cert, nil
}

func (c *certSource) set(certPEM, keyPEM []byte) error {
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return err
	}

	c.cert.Store(&cert)

	return nil
}

// notAfter returns the leaf certificate's expiry, or the zero time without a certificate.
func (c *certSource) notAfter() time.Time {
	cert := c.cert.Load()
	if cert == nil || len(cert.Certificate) == 0 {
		return time.Time{}
	}

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		return time.Time{}
	}

	return leaf.NotAfter
}

// fileCerts loads a certificate and key from disk and reloads them every interval,
// so a renewed pair can be dropped in place without a restart.
func fileCerts(ctx context.Context, log *slog.Logger, certFile, keyFile string, interval time.Duration) (*certSource, error) {
	src := &certSource{}

	load := func() error {
		certPEM, err := os.ReadFile(certFile)
		if err != nil {
			return err
		}

		keyPEM, err := os.ReadFile(keyFile)
		if err != nil {
			return err
		}

		return src.set(certPEM, keyPEM)
	}

	if err := load(); err != nil {
		return nil, fmt.Errorf("loading %s: %w", certFile, err)
	}

	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := load(); err != nil {
					log.Error("reloading certificate", "err", err)
				}
			}
		}
	}()

	return src, nil
}
