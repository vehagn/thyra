// Package enrol is what new machines talk to while Thyra waits for them: they ask for their configs,
// what to start if they're installed already, and report what they do.
package enrol

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/ui"
)

var (
	uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	// serials and MACs are only recorded for a human to compare, so keep them short and
	// printable. Spaces count: firmware that was never given a serial says "Default string".
	labelPattern = regexp.MustCompile(`^[\x20-\x7e]{0,128}$`)
)

// ApprovalTTL is how long an approved config waits to be fetched. Talos asks less and less
// often, about once an hour in the end.
const ApprovalTTL = 2 * time.Hour

// Server is what the machines talk to: GET /v1/config for their config, POST /v1/boot for what to
// start (boot.go), and what they report (reports.go).
type Server struct {
	Store *Store
	Log   *slog.Logger
}

// Handler is what the machines can ask.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/config", s.handleConfig)
	mux.HandleFunc("POST "+protocol.Path, s.handleBoot)

	return mux
}

// Start listens on addr with the certificate in certFile, until stop is called.
func (s *Server) Start(addr, certFile, keyFile string) (stop func(), err error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("couldn't read Thyra's certificate: %w", err)
	}

	l, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	srv := &http.Server{
		Handler:           s.Handler(),
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// net/http's own complaints (a TLS handshake that a machine gave up on) go to the log,
		// not between what we show.
		ErrorLog: slog.NewLogLogger(s.Log.Handler(), slog.LevelWarn),
	}

	api, sent := split(l, s.Log)
	reports := newReports(s.Store, s.Log)

	go func() { _ = reports.Serve(sent) }()
	go func() { _ = srv.ServeTLS(api, "", "") }()

	s.Log.Info("listening", "addr", l.Addr().String())

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_ = srv.Shutdown(ctx)
		reports.Stop()
	}, nil
}

// handleConfig is called by Talos with talos.config=https://<host>/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<token>.
//
// Talos treats any non-200 answer as "try again" and backs off exponentially, so pending
// machines get 503. Never answer 204: Talos takes that as an empty, successful config.
func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	req := Request{
		UUID:       strings.ToLower(q.Get("uuid")),
		Serial:     q.Get("serial"),
		MAC:        strings.ToLower(q.Get("mac")),
		Token:      q.Get("token"),
		RemoteAddr: hostOf(r.RemoteAddr),
	}

	// Talos sends a variable it has no value for as it stands, e.g. "${serial}" from a
	// machine without a serial number, after waiting 90 seconds for one.
	if req.Serial == "${serial}" {
		req.Serial = ""
	}

	if !uuidPattern.MatchString(req.UUID) || !labelPattern.MatchString(req.Serial) ||
		!labelPattern.MatchString(req.MAC) || len(req.Token) > 256 {
		// Said in the log: a machine refused here retries for good, and nothing else shows it.
		s.Log.Warn("config request refused: uuid, serial or mac unreadable", "remote", req.RemoteAddr,
			"uuid", ui.Truncate(req.UUID, 64), "serial", ui.Truncate(req.Serial, 64), "mac", ui.Truncate(req.MAC, 64))
		http.Error(w, "bad request", http.StatusBadRequest)

		return
	}

	cfg, outcome := s.Store.Fetch(req)

	attrs := []any{
		"uuid", req.UUID, "serial", req.Serial, "mac", req.MAC, "remote", req.RemoteAddr,
		"outcome", string(outcome), "tokenPresented", req.Token != "",
	}

	switch outcome {
	case OutcomeServed:
		s.Log.Info("config served", attrs...)

		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(cfg)

		clear(cfg)

		return
	case OutcomeTokenMismatch:
		s.Log.Warn("a machine presented the wrong token for the UUID of one that waits for its config", attrs...)
	case OutcomeReenrol:
		s.Log.Warn("the machine asked for a config again", attrs...)
	case OutcomeExpired:
		s.Log.Info("approval expired before the machine fetched it", attrs...)
	default:
		s.Log.Info("machine pending", attrs...)
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "30")
	http.Error(w, "pending", http.StatusServiceUnavailable)
}

// hostOf is an address without its port.
func hostOf(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}

	return host
}
