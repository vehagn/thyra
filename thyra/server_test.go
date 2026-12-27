package main

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	testUUID      = "4c4c4544-0042-3510-8052-b4c04f4d3233"
	testNodeToken = "node-secret"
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

	h := (&Server{store: e.store, log: slog.New(slog.DiscardHandler)}).Handler()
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

// machine is what Thyra knows of a machine.
func (e *testEnv) machine(uuid string) Machine {
	e.t.Helper()

	list := e.store.List()

	i := slices.IndexFunc(list, func(m Machine) bool { return m.UUID == uuid })
	if i < 0 {
		e.t.Fatalf("no machine %s in %+v", uuid, list)
	}

	return list[i]
}

// approve has a config wait for the machine with testNodeToken.
func (e *testEnv) approve(uuid, config string) {
	e.store.Approve(uuid, []byte(config), HashToken(testNodeToken), approvalTTL)
}

func TestUnknownMachineIsPending(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	code, body := e.fetch(testUUID, testNodeToken)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "pending") {
		t.Fatalf("got %d %q, want 503 pending", code, body)
	}

	if m := e.machine(testUUID); m.State != StatePending || m.Serial != "SN123" || m.TokenSHA256 != HashToken(testNodeToken) {
		t.Fatalf("unexpected machine: %+v", m)
	}
}

func TestApprovedConfigIsServedOnce(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	e.approve(testUUID, "machine: {}\n")

	code, body := e.fetch(testUUID, testNodeToken)
	if code != http.StatusOK || body != "machine: {}\n" {
		t.Fatalf("got %d %q, want the config", code, body)
	}

	code, _ = e.fetch(testUUID, testNodeToken)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("second fetch got %d, want 503", code)
	}

	if m := e.machine(testUUID); m.State != StatePending {
		t.Fatalf("it asked again, and is %s", m.State)
	}
}

func TestWrongTokenGetsNothing(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	e.approve(testUUID, "machine: {}\n")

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

// The UUID isn't a secret, so somebody who only knows that doesn't get in the way of the machine.
func TestUUIDAlone(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	e.fetch(testUUID, testNodeToken)
	e.fetch(testUUID, "junk")

	if !slices.ContainsFunc(e.store.List(), func(m Machine) bool { return m.UUID == testUUID && m.TokenSHA256 == HashToken(testNodeToken) }) {
		t.Errorf("the machine is gone: %+v", e.store.List())
	}

	e.approve(testUUID, "machine: {}\n")
	e.fetch(testUUID, "junk")

	if code, body := e.fetch(testUUID, testNodeToken); code != http.StatusOK || body != "machine: {}\n" {
		t.Errorf("got %d %q, want the config", code, body)
	}
}

func TestApprovalExpires(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	e.approve(testUUID, "machine: {}\n")

	e.now = e.now.Add(approvalTTL + time.Minute)

	if code, _ := e.fetch(testUUID, testNodeToken); code != http.StatusServiceUnavailable {
		t.Fatalf("got %d after expiry, want 503", code)
	}
}

func TestBadRequests(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	for _, uuid := range []string{"", "not-a-uuid", "../../etc"} {
		if code, _ := e.fetch(uuid, ""); code != http.StatusBadRequest {
			t.Errorf("uuid %q: got %d, want 400", uuid, code)
		}
	}
}

func TestTableIsBoundedAndKeepsApprovals(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)

	approved := "00000000-0000-0000-0000-000000000000"
	e.approve(approved, "x")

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

// A machine without a serial number sends the variable as it stands: it has no
// serial.
func TestNoSerial(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)
	uuid := "03000200-0400-0500-0006-0007000800aa"

	resp, err := http.Get(e.srv.URL + "/v1/config?uuid=" + uuid + "&serial=" + url.QueryEscape("${serial}") + "&mac=02:00:00:aa:bb:cc&token=t")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if m := e.machine(uuid); m.Serial != "" {
		t.Fatalf("machine: %+v", m)
	}
}

// Firmware that was never given a serial number says "Default string" (the Odroid H5's):
// a space is fine.
func TestSerialWithSpace(t *testing.T) {
	t.Parallel()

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

	if m := e.machine(uuid); m.Serial != "Default string" {
		t.Fatalf("machine: %+v", m)
	}
}
