package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// Web login: a username and a bcrypt password hash from the environment, and server-side
// sessions in memory. A restart logs everyone out, which is fine for one admin.
//
// The CLI keeps using the bearer token; either one opens the admin API.

const (
	sessionCookie = "__Host-thyra" // __Host-: Secure, Path=/, no Domain, so no other host can set it
	maxSessions   = 64
	loginWindow   = 15 * time.Minute
	loginFailures = 5 // per address per window
)

type Auth struct {
	user         string
	passwordHash []byte // bcrypt; empty disables web login
	sessionTTL   time.Duration
	now          func() time.Time

	mu       sync.Mutex
	sessions map[string]time.Time // sha256(session id) -> expiry
	failures map[string]*failure  // remote address -> recent failures
}

type failure struct {
	count int
	since time.Time
}

func NewAuth(user, passwordHash string, ttl time.Duration) *Auth {
	return &Auth{
		user:         user,
		passwordHash: []byte(passwordHash),
		sessionTTL:   ttl,
		now:          time.Now,
		sessions:     map[string]time.Time{},
		failures:     map[string]*failure{},
	}
}

func (a *Auth) enabled() bool { return a != nil && len(a.passwordHash) > 0 }

// session reports whether the request carries a live session cookie.
func (a *Auth) session(r *http.Request) bool {
	if !a.enabled() {
		return false
	}

	c, err := r.Cookie(sessionCookie)
	if err != nil || c.Value == "" {
		return false
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	key := HashToken(c.Value)

	exp, ok := a.sessions[key]
	if ok && a.now().After(exp) {
		delete(a.sessions, key)

		return false
	}

	return ok
}

// limited reports whether addr has failed to log in too often recently.
func (a *Auth) limited(addr string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()

	f := a.failures[addr]

	return f != nil && f.count >= loginFailures && a.now().Sub(f.since) < loginWindow
}

func (a *Auth) recordFailure(addr string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	now := a.now()
	for k, f := range a.failures { // keep the table small
		if now.Sub(f.since) >= loginWindow {
			delete(a.failures, k)
		}
	}

	f := a.failures[addr]
	if f == nil {
		f = &failure{since: now}
		a.failures[addr] = f
	}

	f.count++
}

func (a *Auth) newSession() (string, time.Time, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", time.Time{}, err
	}

	id := hex.EncodeToString(b)
	now := a.now()
	exp := now.Add(a.sessionTTL)

	a.mu.Lock()
	defer a.mu.Unlock()

	for k, e := range a.sessions {
		if now.After(e) {
			delete(a.sessions, k)
		}
	}

	if len(a.sessions) >= maxSessions { // drop the one closest to expiry
		var oldest string

		for k, e := range a.sessions {
			if oldest == "" || e.Before(a.sessions[oldest]) {
				oldest = k
			}
		}

		delete(a.sessions, oldest)
	}

	a.sessions[HashToken(id)] = exp

	return id, exp, nil
}

func (a *Auth) endSession(r *http.Request) {
	if c, err := r.Cookie(sessionCookie); err == nil {
		a.mu.Lock()
		delete(a.sessions, HashToken(c.Value))
		a.mu.Unlock()
	}
}

// dummyHash keeps a wrong username as slow as a wrong password.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("thyra"), bcrypt.DefaultCost)

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !s.auth.enabled() {
		http.Error(w, "web login is not configured (THYRA_ADMIN_PASSWORD_HASH)", http.StatusNotFound)

		return
	}

	addr := remoteIP(r)
	if s.auth.limited(addr) {
		s.log.Warn("login rate limited", "remote", addr)
		w.Header().Set("Retry-After", "900")
		http.Error(w, "too many failed logins, try again later", http.StatusTooManyRequests)

		return
	}

	var body struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}

	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)

		return
	}

	hash := s.auth.passwordHash
	userOK := body.User == s.auth.user

	if !userOK {
		hash = dummyHash
	}

	if bcrypt.CompareHashAndPassword(hash, []byte(body.Password)) != nil || !userOK {
		s.auth.recordFailure(addr)
		s.log.Warn("login failed", "user", body.User, "remote", addr)
		http.Error(w, "wrong username or password", http.StatusUnauthorized)

		return
	}

	id, exp, err := s.auth.newSession()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)

		return
	}

	http.SetCookie(w, sessionCookieWith(id, exp))
	s.log.Info("login", "user", body.User, "remote", addr)
	writeJSON(w, http.StatusOK, map[string]any{"user": s.auth.user, "expires": exp})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	s.auth.endSession(r)
	c := sessionCookieWith("", time.Time{})
	c.MaxAge = -1
	http.SetCookie(w, c)
	w.WriteHeader(http.StatusNoContent)
}

func sessionCookieWith(value string, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", Expires: expires,
		Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode,
	}
}

// handleSession tells the page whether it is logged in, and whether login is possible.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"loggedIn":     s.auth.session(r),
		"loginEnabled": s.auth.enabled(),
	})
}

// sameOriginOnly refuses requests that a browser marks as coming from another site. It
// guards cookie-authenticated writes, on top of SameSite=Strict.
func sameOriginOnly(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !sameOrigin(r) {
			http.Error(w, "cross-site request", http.StatusForbidden)

			return
		}

		next(w, r)
	})
}

// sameOrigin: browsers send Sec-Fetch-Site; older ones send Origin.
func sameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		return site == "same-origin"
	}

	origin := r.Header.Get("Origin")
	if origin == "" {
		return false
	}

	_, host, _ := strings.Cut(origin, "://")

	return host == r.Host
}

// hashPassword is `thyra hash-password`: reads a password on stdin, prints its bcrypt hash.
func hashPassword(stdin io.Reader, stdout io.Writer) error {
	b, err := io.ReadAll(io.LimitReader(stdin, 1024))
	if err != nil {
		return err
	}

	h, err := bcryptHash(strings.TrimRight(string(b), "\r\n"))
	if err != nil {
		return err
	}

	_, err = io.WriteString(stdout, h+"\n")

	return err
}

// bcryptHash is the bcrypt hash of a web login password, which must be 12 to 72 bytes.
// checkPassword says what is wrong with a web password: 12 to 72 bytes, as bcrypt uses
// no more.
func checkPassword(pw string) error {
	if len(pw) < 12 {
		return errString("use a password of at least 12 characters")
	}

	if len(pw) > 72 {
		return errString("bcrypt uses at most 72 bytes of a password: use a shorter one")
	}

	return nil
}

func bcryptHash(pw string) (string, error) {
	if err := checkPassword(pw); err != nil {
		return "", err
	}

	h, err := bcrypt.GenerateFromPassword([]byte(pw), 12)
	if err != nil {
		return "", err
	}

	return string(h), nil
}

type errString string

func (e errString) Error() string { return string(e) }
