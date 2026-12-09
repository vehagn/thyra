package main

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const testPassword = "correct horse battery"

type authEnv struct {
	t   *testing.T
	srv *httptest.Server
	c   *http.Client
	now time.Time
}

func newAuthEnv(t *testing.T) *authEnv {
	t.Helper()

	hash, err := bcrypt.GenerateFromPassword([]byte(testPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}

	// Real time, because the client's cookie jar drops cookies whose Expires is in the past.
	e := &authEnv{t: t, now: time.Now()}
	auth := NewAuth("admin", string(hash), time.Hour)
	auth.now = func() time.Time { return e.now }

	s := &Server{
		store:            NewStore(4),
		auth:             auth,
		adminTokenSHA256: HashToken(testAdminToken),
		maxConfigBytes:   1 << 20,
		defaultTTL:       time.Hour,
		maxTTL:           2 * time.Hour,
		log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	// TLS, because the session cookie is Secure and a client won't send it over plain HTTP.
	e.srv = httptest.NewTLSServer(s.Handler())
	t.Cleanup(e.srv.Close)

	e.c = e.srv.Client()
	e.c.Jar, _ = cookiejar.New(nil)

	return e
}

func (e *authEnv) do(method, path, body, site string) int {
	e.t.Helper()

	req, _ := http.NewRequest(method, e.srv.URL+path, bytes.NewBufferString(body))
	if site != "" {
		req.Header.Set("Sec-Fetch-Site", site)
	}

	resp, err := e.c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()

	_, _ = io.Copy(io.Discard, resp.Body)

	return resp.StatusCode
}

func (e *authEnv) login(user, pw string) int {
	return e.do("POST", "/v1/login", `{"user":"`+user+`","password":"`+pw+`"}`, "same-origin")
}

func TestLoginSessionLogout(t *testing.T) {
	e := newAuthEnv(t)

	if got := e.do("GET", "/v1/machines", "", ""); got != http.StatusUnauthorized {
		t.Fatalf("before login: %d", got)
	}

	if got := e.login("admin", testPassword); got != http.StatusOK {
		t.Fatalf("login: %d", got)
	}

	if got := e.do("GET", "/v1/machines", "", ""); got != http.StatusOK {
		t.Fatalf("list with session: %d", got)
	}

	// Writes with a session must come from the page itself.
	if got := e.do("DELETE", "/v1/machines/"+testUUID, "", "cross-site"); got != http.StatusForbidden {
		t.Fatalf("cross-site delete: %d", got)
	}

	if got := e.do("DELETE", "/v1/machines/"+testUUID, "", "same-origin"); got != http.StatusNotFound {
		t.Fatalf("same-origin delete reached the handler: %d", got)
	}

	if got := e.do("POST", "/v1/logout", "", "same-origin"); got != http.StatusNoContent {
		t.Fatalf("logout: %d", got)
	}

	if got := e.do("GET", "/v1/machines", "", ""); got != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", got)
	}
}

func TestSessionExpires(t *testing.T) {
	e := newAuthEnv(t)

	if got := e.login("admin", testPassword); got != http.StatusOK {
		t.Fatalf("login: %d", got)
	}

	e.now = e.now.Add(time.Hour + time.Second)

	if got := e.do("GET", "/v1/machines", "", ""); got != http.StatusUnauthorized {
		t.Fatalf("expired session: %d", got)
	}
}

func TestLoginRejects(t *testing.T) {
	e := newAuthEnv(t)

	if got := e.login("admin", "wrong password!"); got != http.StatusUnauthorized {
		t.Fatalf("wrong password: %d", got)
	}

	if got := e.login("root", testPassword); got != http.StatusUnauthorized {
		t.Fatalf("wrong user: %d", got)
	}

	if got := e.do("POST", "/v1/login", `{"user":"admin","password":"`+testPassword+`"}`, "cross-site"); got != http.StatusForbidden {
		t.Fatalf("cross-site login: %d", got)
	}
}

func TestLoginRateLimit(t *testing.T) {
	e := newAuthEnv(t)

	for range loginFailures {
		e.login("admin", "nope nope nope")
	}

	if got := e.login("admin", testPassword); got != http.StatusTooManyRequests {
		t.Fatalf("after %d failures: %d", loginFailures, got)
	}

	e.now = e.now.Add(loginWindow)

	if got := e.login("admin", testPassword); got != http.StatusOK {
		t.Fatalf("after the window: %d", got)
	}
}

func TestLoginDisabled(t *testing.T) {
	s := &Server{store: NewStore(1), auth: NewAuth("admin", "", time.Hour),
		adminTokenSHA256: HashToken(testAdminToken), log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	req := httptest.NewRequest("POST", "/v1/login", strings.NewReader(`{}`))
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Fatalf("login with no hash configured: %d", w.Code)
	}
}

func TestHashPassword(t *testing.T) {
	var out bytes.Buffer
	if err := hashPassword(strings.NewReader(testPassword+"\n"), &out); err != nil {
		t.Fatal(err)
	}

	if bcrypt.CompareHashAndPassword(bytes.TrimSpace(out.Bytes()), []byte(testPassword)) != nil {
		t.Fatal("hash does not match the password")
	}

	if err := hashPassword(strings.NewReader("short\n"), io.Discard); err == nil {
		t.Fatal("short password accepted")
	}
}
