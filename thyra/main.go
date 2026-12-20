// Command thyra hands Talos machine configs to approved machines.
//
// A machine boots Talos from its boot medium (a USB stick, an SD card, an eMMC) with
//
//	talos.config=https://<domain>:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
//
// and keeps asking until someone approves it by pushing a rendered config with the admin
// API. The config is held in memory only, served once, then dropped. Nothing is written to
// disk except the ACME account and certificate.
//
// The same binary is the admin CLI: thyra machines | approve | revoke | forget,
// thyra render for the configs in talos/, thyra plan and status for the followed
// repository, and thyra hash-password for the web login.
//
// Given a repository (THYRA_REPO) and trusted signers (THYRA_ALLOWED_SIGNERS), the server
// also follows a branch: it verifies the head's SSH signature, plans what it would change
// and checks the rollout gates, and serves that at GET /v1/plan and GET /v1/rollout.
// thyra serve runs the server, which is how the container starts it.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	if err := execute(context.Background()); err != nil {
		if errors.Is(err, errInterrupted) || errors.Is(err, context.Canceled) {
			os.Exit(130) // as a shell reports a Ctrl-C
		}

		if code, ok := errors.AsType[exitCode](err); ok {
			os.Exit(int(code))
		}

		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}

	return fallback
}

// envParsed is the parsed value of an environment variable, or fallback if it is unset
// or does not parse.
func envParsed[T any](key string, fallback T, parse func(string) (T, error)) T {
	if v := os.Getenv(key); v != "" {
		if parsed, err := parse(v); err == nil {
			return parsed
		}
	}

	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	return envParsed(key, fallback, time.ParseDuration)
}

func envInt(key string, fallback int) int {
	return envParsed(key, fallback, strconv.Atoi)
}

func serve(args []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	return serveContext(ctx, args, os.Stdout)
}

// serveContext runs the server until ctx ends, logging JSON to logOut. thyra bootstrap
// runs it in the background this way.
func serveContext(ctx context.Context, args []string, logOut io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)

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
		interval   = fs.Duration("interval", envDuration("THYRA_INTERVAL", time.Minute), "how often to fetch the repository")
		gitOpts    = addGitFlags(fs)
		publish    = fs.String("publish", env("THYRA_PUBLISH", "auto"), "write the status mirror, the thyroros.dev Cluster, Machines and RolloutPolicy with their status, into the cluster: auto (when Thyra runs in it), true (also with --kubeconfig) or false")
	)

	if pos, err := parseArgs(fs, args); err != nil {
		return err
	} else if len(pos) > 0 {
		return fmt.Errorf("thyra serve takes flags only, not %q", pos[0])
	}

	log := slog.New(slog.NewJSONHandler(logOut, nil))

	*adminHash = strings.ToLower(strings.TrimSpace(*adminHash))
	if !sha256Pattern.MatchString(*adminHash) {
		if *adminHash == "" {
			return errors.New("no admin token: run thyra serve in a cluster repository (thyra init makes one, with .thyra/admin-token), " +
				"or set THYRA_ADMIN_TOKEN_SHA256 to the hex sha256 of the admin token")
		}

		return errors.New("THYRA_ADMIN_TOKEN_SHA256 must be the hex sha256 of the admin token")
	}

	if *pwHash != "" && !strings.HasPrefix(*pwHash, "$2") {
		return errors.New("THYRA_ADMIN_PASSWORD_HASH must be a bcrypt hash from 'thyra hash-password'")
	}

	if *pwHash == "" {
		log.Warn("web login disabled: THYRA_ADMIN_PASSWORD_HASH is not set")
	}

	srv := &Server{
		store:            NewStore(*maxEntries),
		auth:             NewAuth(*adminUser, *pwHash, *sessionTTL),
		adminTokenSHA256: *adminHash,
		maxConfigBytes:   4 << 20,
		defaultTTL:       *defaultTTL,
		maxTTL:           *maxTTL,
		log:              log,
	}

	if gitOpts.enabled() {
		planner, err := gitOpts.planner(ctx)
		if err != nil {
			return err
		}

		srv.vault = newVault()
		srv.watch = &watcher{planner: planner, interval: *interval, log: log,
			opts: gitOpts, vault: srv.vault, store: srv.store}

		if srv.watch.pub, err = gitOpts.publisher(*publish, log); err != nil {
			return err
		}
		go srv.watch.run(ctx)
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

	var (
		certs *certSource
		err   error
	)

	switch *tlsMode {
	case "acme":
		if *domain == "" || *email == "" {
			return errors.New("acme mode needs THYRA_DOMAIN and ACME_EMAIL")
		}

		certs, err = acmeCerts(ctx, log, acmeConfig{
			Domain:     *domain,
			Email:      *email,
			Dir:        filepath.Join(*dataDir, "acme"),
			CADirURL:   *acmeCA,
			RenewBelow: 30 * 24 * time.Hour,
		})
	case "files":
		certs, err = fileCerts(ctx, log, *certFile, *keyFile, time.Hour)
	case "off":
		log.Warn("TLS is off: configs travel in clear text, use only for testing")
	default:
		return fmt.Errorf("unknown tls mode %q", *tlsMode)
	}

	if err != nil {
		return err
	}

	if certs != nil {
		httpServer.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.GetCertificate}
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
