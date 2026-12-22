package main

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	uuidPattern   = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// serials and MACs are only recorded for a human to compare, so keep them short and
	// printable. Spaces count: firmware that was never given a serial says "Default string".
	labelPattern = regexp.MustCompile(`^[\x20-\x7e]{0,128}$`)
)

// Server is the HTTP API. Machines call GET /v1/config; the machine list and actions need
// the admin bearer token.
type Server struct {
	store            *Store
	adminTokenSHA256 string
	maxConfigBytes   int64
	defaultTTL       time.Duration
	maxTTL           time.Duration
	log              *slog.Logger
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})

	mux.HandleFunc("GET /v1/config", s.handleConfig)

	mux.Handle("GET /v1/machines", s.admin(s.handleList))
	mux.Handle("PUT /v1/machines/{uuid}/config", s.admin(s.handleApprove))
	mux.Handle("DELETE /v1/machines/{uuid}/config", s.admin(s.handleRevoke))
	mux.Handle("DELETE /v1/machines/{uuid}", s.admin(s.handleForget))

	return securityHeaders(mux)
}

func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Strict-Transport-Security", "max-age=31536000")
		next.ServeHTTP(w, r)
	})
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
		RemoteAddr: remoteIP(r),
	}

	// Talos sends a variable it has no value for as it stands, e.g. "${serial}" from a
	// machine without a serial number, after waiting 90 seconds for one.
	if req.Serial == "${serial}" {
		req.Serial, req.NoSerial = "", true
	}

	if !uuidPattern.MatchString(req.UUID) || !labelPattern.MatchString(req.Serial) ||
		!labelPattern.MatchString(req.MAC) || len(req.Token) > 256 {
		// Said in the log: a machine refused here retries for good, and nothing else shows it.
		s.log.Warn("config request refused: uuid, serial or mac unreadable", "remote", req.RemoteAddr,
			"uuid", truncate(req.UUID, 64), "serial", truncate(req.Serial, 64), "mac", truncate(req.MAC, 64))
		http.Error(w, "bad request", http.StatusBadRequest)

		return
	}

	cfg, outcome := s.store.Fetch(req)

	attrs := []any{
		"uuid", req.UUID, "serial", req.Serial, "mac", req.MAC, "remote", req.RemoteAddr,
		"outcome", string(outcome), "tokenPresented", req.Token != "",
	}

	switch outcome {
	case OutcomeServed:
		s.log.Info("config served", attrs...)

		w.Header().Set("Content-Type", "application/yaml")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(cfg)

		clear(cfg)

		return
	case OutcomeTokenMismatch:
		s.log.Warn("approved machine presented the wrong token", attrs...)
	case OutcomeReenrol:
		s.log.Warn("enrolled machine asked for a config again", attrs...)
	case OutcomeExpired:
		s.log.Info("approval expired before the machine fetched it", attrs...)
	default:
		s.log.Info("machine pending", attrs...)
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "30")
	http.Error(w, "pending", http.StatusServiceUnavailable)
}

// machineList is what GET /v1/machines answers.
type machineList struct {
	Machines []Machine `json:"machines"`
	// Stopped are the addresses of the machines that stopped before they asked, and when.
	Stopped map[string]time.Time `json:"stopped"`
}

func (s *Server) handleList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, machineList{s.store.List(), s.store.Stopped()})
}

// handleApprove takes the rendered config as the body. Query parameters:
//
//	tokenSha256  hex sha256 of the machine's enrolment token (required)
//	ttl          how long to hold the config, e.g. 90m (optional, capped)
func (s *Server) handleApprove(w http.ResponseWriter, r *http.Request) {
	uuid, ok := pathUUID(w, r)
	if !ok {
		return
	}

	tokenHash := strings.ToLower(r.URL.Query().Get("tokenSha256"))
	if !sha256Pattern.MatchString(tokenHash) {
		http.Error(w, "tokenSha256 must be a hex sha256", http.StatusBadRequest)

		return
	}

	ttl := s.defaultTTL

	if v := r.URL.Query().Get("ttl"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			http.Error(w, "invalid ttl", http.StatusBadRequest)

			return
		}

		ttl = min(d, s.maxTTL)
	}

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.maxConfigBytes))
	if err != nil {
		http.Error(w, "config too large or unreadable", http.StatusRequestEntityTooLarge)

		return
	}

	if len(body) == 0 {
		http.Error(w, "empty config", http.StatusBadRequest)

		return
	}

	m, err := s.store.Approve(uuid, body, tokenHash, ttl)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	s.log.Info("machine approved", "uuid", uuid, "until", m.ApprovedUntil, "admin", remoteIP(r))
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	uuid, ok := pathUUID(w, r)
	if !ok {
		return
	}

	m, err := s.store.Revoke(uuid)
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)

		return
	}

	s.log.Info("approval revoked", "uuid", m.UUID, "admin", remoteIP(r))
	writeJSON(w, http.StatusOK, m)
}

func (s *Server) handleForget(w http.ResponseWriter, r *http.Request) {
	uuid, ok := pathUUID(w, r)
	if !ok {
		return
	}

	if err := s.store.Forget(uuid); errors.Is(err, ErrNotFound) {
		http.Error(w, "not found", http.StatusNotFound)

		return
	}

	s.log.Info("machine forgotten", "uuid", uuid, "admin", remoteIP(r))
	w.WriteHeader(http.StatusNoContent)
}

// admin lets a request through with "Authorization: Bearer <token>" matching the configured
// sha256.
func (s *Server) admin(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			if equalHash(HashToken(token), s.adminTokenSHA256) {
				next(w, r)

				return
			}
		}

		s.log.Warn("admin request rejected", "path", r.URL.Path, "remote", remoteIP(r))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
}

// pathUUID reads the {uuid} path value, answering 400 itself if it isn't one.
func pathUUID(w http.ResponseWriter, r *http.Request) (string, bool) {
	uuid := strings.ToLower(r.PathValue("uuid"))
	if !uuidPattern.MatchString(uuid) {
		http.Error(w, "invalid uuid", http.StatusBadRequest)

		return "", false
	}

	return uuid, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func remoteIP(r *http.Request) string { return hostOf(r.RemoteAddr) }

// hostOf is an address without its port.
func hostOf(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}

	return host
}
