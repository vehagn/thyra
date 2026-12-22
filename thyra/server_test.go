package main

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const (
	testUUID       = "4c4c4544-0042-3510-8052-b4c04f4d3233"
	testAdminToken = "admin-secret"
	testNodeToken  = "node-secret"
)

type testEnv struct {
	t     *testing.T
	srv   *httptest.Server
	store *Store
	now   time.Time
}

// newTestEnv is a Thyra on this machine, with its handler inside those of wrap.
func newTestEnv(t *testing.T, wrap ...func(http.Handler) http.Handler) *testEnv {
	t.Helper()

	e := &testEnv{t: t, now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)}
	e.store = NewStore(4)
	e.store.now = func() time.Time { return e.now }

	s := &Server{
		store:            e.store,
		adminTokenSHA256: HashToken(testAdminToken),
		maxConfigBytes:   1 << 20,
		defaultTTL:       time.Hour,
		maxTTL:           2 * time.Hour,
		log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	h := s.Handler()
	for _, w := range wrap {
		h = w(h)
	}

	e.srv = httptest.NewServer(h)
	t.Cleanup(e.srv.Close)

	return e
}

func (e *testEnv) fetch(uuid, token string) (int, string) {
	e.t.Helper()

	resp, err := http.Get(e.srv.URL + "/v1/config?uuid=" + uuid + "&serial=SN123&mac=02:00:00:aa:bb:cc&token=" + token)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(body)
}

func (e *testEnv) admin(method, path, adminToken, body string) (int, string) {
	e.t.Helper()

	req, _ := http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+adminToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()

	out, _ := io.ReadAll(resp.Body)

	return resp.StatusCode, string(out)
}

func approvePath(uuid, token string) string {
	return "/v1/machines/" + uuid + "/config?tokenSha256=" + HashToken(token)
}

func TestUnknownMachineIsPending(t *testing.T) {
	e := newTestEnv(t)

	code, body := e.fetch(testUUID, testNodeToken)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "pending") {
		t.Fatalf("got %d %q, want 503 pending", code, body)
	}

	code, body = e.admin("GET", "/v1/machines", testAdminToken, "")
	if code != http.StatusOK {
		t.Fatalf("list: %d", code)
	}

	var list struct{ Machines []Machine }
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatal(err)
	}

	if len(list.Machines) != 1 || list.Machines[0].State != StatePending || list.Machines[0].Serial != "SN123" ||
		list.Machines[0].TokenSHA256 != HashToken(testNodeToken) {
		t.Fatalf("unexpected list: %s", body)
	}
}

func TestApprovedConfigIsServedOnce(t *testing.T) {
	e := newTestEnv(t)

	if code, body := e.admin("PUT", approvePath(testUUID, testNodeToken), testAdminToken, "machine: {}\n"); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, body)
	}

	code, body := e.fetch(testUUID, testNodeToken)
	if code != http.StatusOK || body != "machine: {}\n" {
		t.Fatalf("got %d %q, want the config", code, body)
	}

	code, _ = e.fetch(testUUID, testNodeToken)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("second fetch got %d, want 503", code)
	}

	_, body = e.admin("GET", "/v1/machines", testAdminToken, "")
	if !strings.Contains(body, `"reenrol": true`) {
		t.Fatalf("second fetch should be flagged as reenrol: %s", body)
	}

	if strings.Contains(body, "machine: {}") {
		t.Fatal("listing leaked the config")
	}
}

func TestWrongTokenGetsNothing(t *testing.T) {
	e := newTestEnv(t)

	e.admin("PUT", approvePath(testUUID, testNodeToken), testAdminToken, "machine: {}\n")

	for _, token := range []string{"", "guess"} {
		if code, _ := e.fetch(testUUID, token); code != http.StatusServiceUnavailable {
			t.Fatalf("token %q got %d, want 503", token, code)
		}
	}

	// the right token still works afterwards
	if code, _ := e.fetch(testUUID, testNodeToken); code != http.StatusOK {
		t.Fatalf("got %d, want 200", code)
	}
}

func TestApprovalExpires(t *testing.T) {
	e := newTestEnv(t)

	e.admin("PUT", approvePath(testUUID, testNodeToken)+"&ttl=10m", testAdminToken, "machine: {}\n")

	e.now = e.now.Add(11 * time.Minute)

	if code, _ := e.fetch(testUUID, testNodeToken); code != http.StatusServiceUnavailable {
		t.Fatalf("got %d after expiry, want 503", code)
	}
}

func TestTTLIsCapped(t *testing.T) {
	e := newTestEnv(t)

	_, body := e.admin("PUT", approvePath(testUUID, testNodeToken)+"&ttl=100h", testAdminToken, "x")

	var m Machine
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}

	if got := m.ApprovedUntil.Sub(e.now); got != 2*time.Hour {
		t.Fatalf("ttl %s, want capped at 2h", got)
	}
}

func TestAdminNeedsToken(t *testing.T) {
	e := newTestEnv(t)

	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/machines"},
		{"PUT", approvePath(testUUID, testNodeToken)},
		{"DELETE", "/v1/machines/" + testUUID + "/config"},
		{"DELETE", "/v1/machines/" + testUUID},
	} {
		if code, _ := e.admin(tc.method, tc.path, "wrong", "x"); code != http.StatusUnauthorized {
			t.Errorf("%s %s: got %d, want 401", tc.method, tc.path, code)
		}
	}
}

func TestApproveNeedsTokenHash(t *testing.T) {
	e := newTestEnv(t)

	if code, _ := e.admin("PUT", "/v1/machines/"+testUUID+"/config", testAdminToken, "x"); code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", code)
	}
}

func TestRevoke(t *testing.T) {
	e := newTestEnv(t)

	e.admin("PUT", approvePath(testUUID, testNodeToken), testAdminToken, "x")

	if code, _ := e.admin("DELETE", "/v1/machines/"+testUUID+"/config", testAdminToken, ""); code != http.StatusOK {
		t.Fatalf("revoke: %d", code)
	}

	if code, _ := e.fetch(testUUID, testNodeToken); code != http.StatusServiceUnavailable {
		t.Fatalf("got %d after revoke, want 503", code)
	}
}

func TestBadRequests(t *testing.T) {
	e := newTestEnv(t)

	for _, uuid := range []string{"", "not-a-uuid", "../../etc"} {
		if code, _ := e.fetch(uuid, ""); code != http.StatusBadRequest {
			t.Errorf("uuid %q: got %d, want 400", uuid, code)
		}
	}
}

func TestTableIsBoundedAndKeepsApprovals(t *testing.T) {
	e := newTestEnv(t)

	approved := "00000000-0000-0000-0000-000000000000"
	e.admin("PUT", approvePath(approved, testNodeToken), testAdminToken, "x")

	for i := range 10 {
		e.now = e.now.Add(time.Second)
		e.fetch(strings.Replace(testUUID, "3233", "32"+string(rune('a'+i))+"0", 1), "")
	}

	list := e.store.List()
	if len(list) > 4 {
		t.Fatalf("table has %d entries, want at most 4", len(list))
	}

	if code, _ := e.fetch(approved, testNodeToken); code != http.StatusOK {
		t.Fatalf("approved machine was evicted: %d", code)
	}
}

// A machine without a serial number sends the variable as it stands: Thyra shows no
// serial and says why that machine is slow to ask.
func TestNoSerial(t *testing.T) {
	e := newTestEnv(t)
	uuid := "03000200-0400-0500-0006-0007000800aa"

	resp, err := http.Get(e.srv.URL + "/v1/config?uuid=" + uuid + "&serial=" + url.QueryEscape("${serial}") + "&mac=02:00:00:aa:bb:cc&token=t")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if m, ok := e.store.Get(uuid); !ok || m.Serial != "" || !m.NoSerial {
		t.Fatalf("machine: %+v", m)
	}
}

// Firmware that was never given a serial number says "Default string" (the Odroid H5's):
// a space is fine.
func TestSerialWithSpace(t *testing.T) {
	e := newTestEnv(t)
	uuid := "1e000000-4506-43e1-0101-001e0645e144"

	resp, err := http.Get(e.srv.URL + "/v1/config?uuid=" + uuid + "&serial=Default+string&mac=00:1e:06:45:e6:76&token=t")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status %d, want 503 (pending)", resp.StatusCode)
	}

	if m, ok := e.store.Get(uuid); !ok || m.Serial != "Default string" {
		t.Fatalf("machine: %+v, %v", m, ok)
	}
}
