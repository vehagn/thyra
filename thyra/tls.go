package main

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-acme/lego/v4/certcrypto"
	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/lego"
	"github.com/go-acme/lego/v4/providers/dns/cloudflare"
	"github.com/go-acme/lego/v4/registration"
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

// acmeUser is the ACME account, kept in the data volume so restarts reuse it.
type acmeUser struct {
	Email        string                 `json:"email"`
	Registration *registration.Resource `json:"registration,omitempty"`
	key          crypto.PrivateKey
}

func (u *acmeUser) GetEmail() string                        { return u.Email }
func (u *acmeUser) GetRegistration() *registration.Resource { return u.Registration }
func (u *acmeUser) GetPrivateKey() crypto.PrivateKey        { return u.key }

type acmeConfig struct {
	Domain     string
	Email      string
	Dir        string // cache: account, key and certificate
	CADirURL   string
	RenewBelow time.Duration
}

// acmeCerts gets a Let's Encrypt certificate for one name through a DNS-01 challenge at
// Cloudflare (token in CF_DNS_API_TOKEN), caches it on disk and renews it in the background.
// It blocks until there is a usable certificate.
func acmeCerts(ctx context.Context, log *slog.Logger, cfg acmeConfig) (*certSource, error) {
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}

	src := &certSource{}
	certFile := filepath.Join(cfg.Dir, cfg.Domain+".crt")
	keyFile := filepath.Join(cfg.Dir, cfg.Domain+".key")

	if certPEM, err := os.ReadFile(certFile); err == nil {
		if keyPEM, err := os.ReadFile(keyFile); err == nil {
			if err := src.set(certPEM, keyPEM); err != nil {
				log.Warn("ignoring cached certificate", "err", err)
			}
		}
	}

	obtain := func() error {
		client, err := acmeClient(cfg)
		if err != nil {
			return err
		}

		res, err := client.Certificate.Obtain(certificate.ObtainRequest{Domains: []string{cfg.Domain}, Bundle: true})
		if err != nil {
			return err
		}

		if err := src.set(res.Certificate, res.PrivateKey); err != nil {
			return err
		}

		if err := os.WriteFile(keyFile, res.PrivateKey, 0o600); err != nil {
			return err
		}

		return os.WriteFile(certFile, res.Certificate, 0o600)
	}

	needsRenewal := func() bool {
		return time.Until(src.notAfter()) < cfg.RenewBelow
	}

	// first certificate: retry until we have one, a TLS server without one is useless
	for needsRenewal() {
		err := obtain()
		if err == nil {
			log.Info("certificate obtained", "domain", cfg.Domain, "notAfter", src.notAfter())

			break
		}

		if src.cert.Load() != nil {
			log.Error("renewing certificate, serving the cached one", "err", err)

			break
		}

		log.Error("obtaining certificate, retrying in 1m", "err", err)

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Minute):
		}
	}

	go func() {
		t := time.NewTicker(12 * time.Hour)
		defer t.Stop()

		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !needsRenewal() {
					continue
				}

				if err := obtain(); err != nil {
					log.Error("renewing certificate", "err", err, "notAfter", src.notAfter())
				} else {
					log.Info("certificate renewed", "domain", cfg.Domain, "notAfter", src.notAfter())
				}
			}
		}
	}()

	return src, nil
}

func acmeClient(cfg acmeConfig) (*lego.Client, error) {
	user, err := loadOrCreateAccount(cfg)
	if err != nil {
		return nil, err
	}

	lc := lego.NewConfig(user)
	lc.CADirURL = cfg.CADirURL
	lc.Certificate.KeyType = certcrypto.EC256

	client, err := lego.NewClient(lc)
	if err != nil {
		return nil, err
	}

	provider, err := cloudflare.NewDNSProvider()
	if err != nil {
		return nil, fmt.Errorf("cloudflare DNS provider: %w", err)
	}

	if err := client.Challenge.SetDNS01Provider(provider); err != nil {
		return nil, err
	}

	if user.Registration == nil {
		reg, err := client.Registration.Register(registration.RegisterOptions{TermsOfServiceAgreed: true})
		if err != nil {
			return nil, fmt.Errorf("ACME registration: %w", err)
		}

		user.Registration = reg

		if err := saveAccount(cfg, user); err != nil {
			return nil, err
		}
	}

	return client, nil
}

func loadOrCreateAccount(cfg acmeConfig) (*acmeUser, error) {
	accountFile := filepath.Join(cfg.Dir, "account.json")
	keyFile := filepath.Join(cfg.Dir, "account.key")

	user := &acmeUser{Email: cfg.Email}

	if keyPEM, err := os.ReadFile(keyFile); err == nil {
		block, _ := pem.Decode(keyPEM)
		if block == nil {
			return nil, errors.New("account.key is not PEM")
		}

		key, err := x509.ParseECPrivateKey(block.Bytes)
		if err != nil {
			return nil, err
		}

		user.key = key

		if data, err := os.ReadFile(accountFile); err == nil {
			if err := json.Unmarshal(data, user); err != nil {
				return nil, err
			}
		}

		return user, nil
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}

	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, err
	}

	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return nil, err
	}

	user.key = key

	return user, nil
}

func saveAccount(cfg acmeConfig, user *acmeUser) error {
	data, err := json.MarshalIndent(user, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(filepath.Join(cfg.Dir, "account.json"), data, 0o600)
}
