// Command thyra hands Talos machine configs to approved machines.
//
// A machine boots Talos from its eMMC with
//
//	talos.config=https://<domain>:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
//
// and keeps asking until someone approves it by pushing a rendered config with the admin
// API. The config is held in memory only, served once, then dropped. Nothing is written to
// disk except the ACME account and certificate.
//
// The same binary is the admin CLI: thyra machines | approve | revoke | forget, and
// thyra hash-password for the web login.
// With no subcommand it runs the server, which is how the coordinator starts it.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := dispatch(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "thyra:", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}

	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}

	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}

	return fallback
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)

	var (
		listen     = fs.String("listen", env("THYRA_LISTEN", ":8443"), "address to listen on")
		tlsMode    = fs.String("tls", env("THYRA_TLS", "acme"), "acme, files or off")
		domain     = fs.String("domain", env("THYRA_DOMAIN", ""), "name the certificate is for (acme)")
		email      = fs.String("acme-email", env("ACME_EMAIL", ""), "ACME account email (acme)")
		acmeCA     = fs.String("acme-ca", env("ACME_CA", "https://acme-v02.api.letsencrypt.org/directory"), "ACME directory URL")
		dataDir    = fs.String("data", env("THYRA_DATA", "/data"), "directory for the ACME account and certificate")
		certFile   = fs.String("cert", env("THYRA_TLS_CERT", ""), "certificate file (files)")
		keyFile    = fs.String("key", env("THYRA_TLS_KEY", ""), "key file (files)")
		adminHash  = fs.String("admin-token-sha256", env("THYRA_ADMIN_TOKEN_SHA256", ""), "hex sha256 of the admin bearer token")
		adminUser  = fs.String("admin-user", env("THYRA_ADMIN_USER", "admin"), "username for the web login")
		pwHash     = fs.String("admin-password-hash", env("THYRA_ADMIN_PASSWORD_HASH", ""), "bcrypt hash of the web login password (thyra hash-password); empty disables web login")
		sessionTTL = fs.Duration("session-ttl", envDuration("THYRA_SESSION_TTL", 12*time.Hour), "how long a web login lasts")
		defaultTTL = fs.Duration("ttl", envDuration("THYRA_TTL", 2*time.Hour), "how long an approved config waits to be fetched")
		maxTTL     = fs.Duration("max-ttl", envDuration("THYRA_MAX_TTL", 6*time.Hour), "longest ttl an approval may ask for")
		maxEntries = fs.Int("max-machines", envInt("THYRA_MAX_MACHINES", 256), "size of the machine table")
	)

	if err := fs.Parse(args); err != nil {
		return err
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	*adminHash = strings.ToLower(strings.TrimSpace(*adminHash))
	if !sha256Pattern.MatchString(*adminHash) {
		return errors.New("THYRA_ADMIN_TOKEN_SHA256 must be the hex sha256 of the admin token")
	}

	if *pwHash != "" && !strings.HasPrefix(*pwHash, "$2") {
		return errors.New("THYRA_ADMIN_PASSWORD_HASH must be a bcrypt hash from 'thyra hash-password'")
	}

	if *pwHash == "" {
		log.Warn("web login disabled: THYRA_ADMIN_PASSWORD_HASH is not set")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	srv := &Server{
		store:            NewStore(*maxEntries),
		auth:             NewAuth(*adminUser, *pwHash, *sessionTTL),
		adminTokenSHA256: *adminHash,
		maxConfigBytes:   4 << 20,
		defaultTTL:       *defaultTTL,
		maxTTL:           *maxTTL,
		log:              log,
	}

	httpServer := &http.Server{
		Addr:              *listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	switch *tlsMode {
	case "acme":
		if *domain == "" || *email == "" {
			return errors.New("acme mode needs THYRA_DOMAIN and ACME_EMAIL")
		}

		src, err := acmeCerts(ctx, log, acmeConfig{
			Domain:     *domain,
			Email:      *email,
			Dir:        *dataDir + "/acme",
			CADirURL:   *acmeCA,
			RenewBelow: 30 * 24 * time.Hour,
		})
		if err != nil {
			return err
		}

		httpServer.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: src.GetCertificate}
	case "files":
		src, err := fileCerts(ctx, log, *certFile, *keyFile, time.Hour)
		if err != nil {
			return err
		}

		httpServer.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: src.GetCertificate}
	case "off":
		log.Warn("TLS is off: configs travel in clear text, use only for testing")
	default:
		return fmt.Errorf("unknown tls mode %q", *tlsMode)
	}

	errCh := make(chan error, 1)

	go func() {
		log.Info("listening", "addr", *listen, "tls", *tlsMode, "domain", *domain)

		if httpServer.TLSConfig != nil {
			errCh <- httpServer.ListenAndServeTLS("", "")
		} else {
			errCh <- httpServer.ListenAndServe()
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return httpServer.Shutdown(shutdownCtx)
}
