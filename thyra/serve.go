package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

func serve(args []string) error {
	ctx, stop := signalContext()
	defer stop()

	return serveContext(ctx, args, os.Stdout)
}

// serveContext runs the server until ctx ends, logging JSON to logOut, and returns once a
// sync that runs then has stopped. thyra bootstrap runs it in the background this way.
func serveContext(ctx context.Context, args []string, logOut io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)

	var (
		listen       = fs.String("listen", env("THYRA_LISTEN", ":8443"), "address to listen on")
		tlsMode      = fs.String("tls", env("THYRA_TLS", "files"), "either files (a certificate from thyra ca) or off")
		certFile     = fs.String("cert", env("THYRA_TLS_CERT", ""), "the certificate, with --tls files")
		keyFile      = fs.String("key", env("THYRA_TLS_KEY", ""), "its key, with --tls files")
		adminHash    = fs.String("admin-token-sha256", env("THYRA_ADMIN_TOKEN_SHA256", ""), "hex sha256 of the admin bearer token")
		maxEntries   = fs.Int("max-machines", envInt("THYRA_MAX_MACHINES", 256), "how many machines to keep track of")
		interval     = fs.Duration("interval", envDuration("THYRA_INTERVAL", time.Minute), "how often to read the checkout again")
		gitOpts      = addGitFlags(fs)
		registryAuth = registryAuthFlag(fs)
		hold         = fs.Duration("hold", envDuration("THYRA_HOLD", 12*time.Hour), "how long to keep the secrets in memory. After that, we only take note of new machines (THYRA_HOLD)")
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
			return errors.New("this isn't a cluster repository, since there's no .thyra/ here. Go to the one you have, set up a new one with thyra init, " +
				"or set THYRA_ADMIN_TOKEN_SHA256 to the hex sha256 of an admin token")
		}

		return errors.New("THYRA_ADMIN_TOKEN_SHA256 must be the hex sha256 of the admin token")
	}

	srv := &Server{
		store:            NewStore(*maxEntries),
		adminTokenSHA256: *adminHash,
		maxConfigBytes:   4 << 20,
		log:              log,
	}

	if gitOpts.enabled() {
		planner, err := gitOpts.planner(ctx)
		if err != nil {
			return err
		}

		planner.Rewritten = false // nobody is there to ask

		held := newHeldSecrets()
		watch := &watcher{planner: planner, interval: *interval, log: log,
			opts: gitOpts, secrets: held, store: srv.store}

		// With the bundle, serve hands machines listed in git their configs, and syncs.
		if gitOpts.secrets != "" {
			bundle, docs, err := loadServeSecrets(gitOpts.secrets, *registryAuth)
			if err != nil {
				return err
			}

			log.Info("holding the secrets", "until", held.hold(bundle, docs, *hold))
		} else {
			log.Warn("there's no secrets bundle (THYRA_SECRETS), so we take note of new machines, but can't give them a config")
		}

		watchCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})

		go func() {
			defer close(done)
			watch.run(watchCtx)
		}()

		defer func() {
			cancel()
			<-done
		}()
	}

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// net/http's own complaints (a TLS handshake a client gave up on) go to Thyra's
		// log, not to standard error, where thyra bootstrap shows its progress.
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	var (
		certs *certSource
		err   error
	)

	switch *tlsMode {
	case "files":
		certs, err = fileCerts(ctx, log, *certFile, *keyFile, time.Hour)
	case "off":
		log.Warn("TLS is off, so configs are sent unencrypted. Only use this for testing")
	default:
		return fmt.Errorf("--tls has to be files or off, not %q", *tlsMode)
	}

	if err != nil {
		return err
	}

	if certs != nil {
		httpServer.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certs.GetCertificate}
	}

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}

	errCh := make(chan error, 1)

	if httpServer.TLSConfig != nil {
		api, sent := split(l, log)

		reports := newReports(srv.store, log)
		defer reports.Stop()

		go func() { _ = reports.Serve(sent) }()
		go func() { errCh <- httpServer.ServeTLS(api, "", "") }()
	} else {
		go func() { errCh <- httpServer.Serve(l) }()
	}

	log.Info("listening", "addr", *listen, "tls", *tlsMode)

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return httpServer.Shutdown(shutdownCtx)
}
