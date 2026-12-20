// Command thyra brings up a Talos cluster from a git repository and keeps it in line with
// signed commits, from your own machine.
//
// A machine boots Talos from its boot medium (a USB stick, an SD card, an eMMC) with
//
//	talos.config=https://<address>:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
//
// and keeps asking until thyra serve (or thyra bootstrap, which runs it) hands it its
// config. thyra serve holds the cluster's secrets in memory for as long as it runs; it
// never writes a config to disk. Later changes are a signed commit, thyra plan and
// thyra sync.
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
		listen       = fs.String("listen", env("THYRA_LISTEN", ":8443"), "address to listen on")
		tlsMode      = fs.String("tls", env("THYRA_TLS", "files"), "files (a certificate from thyra ca) or off")
		certFile     = fs.String("cert", env("THYRA_TLS_CERT", ""), "certificate file (files)")
		keyFile      = fs.String("key", env("THYRA_TLS_KEY", ""), "key file (files)")
		adminHash    = fs.String("admin-token-sha256", env("THYRA_ADMIN_TOKEN_SHA256", ""), "hex sha256 of the admin bearer token")
		defaultTTL   = fs.Duration("ttl", envDuration("THYRA_TTL", 2*time.Hour), "how long a config approved by hand waits to be fetched")
		maxTTL       = fs.Duration("max-ttl", envDuration("THYRA_MAX_TTL", 6*time.Hour), "longest ttl an approval by hand may ask for")
		maxEntries   = fs.Int("max-machines", envInt("THYRA_MAX_MACHINES", 256), "size of the machine table")
		interval     = fs.Duration("interval", envDuration("THYRA_INTERVAL", time.Minute), "how often to read the checkout again")
		gitOpts      = addGitFlags(fs)
		secretsFile  = fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle: with it, serve hands machines listed in git their configs and syncs while it runs (THYRA_SECRETS)")
		registryAuth = registryAuthFlag(fs)
		hold         = fs.Duration("hold", envDuration("THYRA_HOLD", 12*time.Hour), "how long serve keeps the secrets before it drops them and only records machines (THYRA_HOLD)")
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

	srv := &Server{
		store:            NewStore(*maxEntries),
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

		if *secretsFile != "" {
			bundle, docs, err := loadLend(*secretsFile, *registryAuth)
			if err != nil {
				return err
			}

			u := srv.vault.lend(bundle, docs, *hold)
			log.Info("holding the secrets", "until", u.Until)
		} else {
			log.Warn("no secrets bundle (THYRA_SECRETS): machines are recorded, but get no config")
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
	case "files":
		certs, err = fileCerts(ctx, log, *certFile, *keyFile, time.Hour)
	case "off":
		log.Warn("TLS is off: configs travel in clear text, use only for testing")
	default:
		return fmt.Errorf("unknown tls mode %q: files or off", *tlsMode)
	}

	if err != nil {
		return err
	}

	if certs != nil {
		httpServer.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.GetCertificate}
	}

	errCh := make(chan error, 1)

	go func() {
		log.Info("listening", "addr", *listen, "tls", *tlsMode)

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
