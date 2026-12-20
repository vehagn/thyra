package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// There is no web page: / is not found, and every answer carries the headers.
func TestNoWebPage(t *testing.T) {
	e := newTestEnv(t)

	for _, path := range []string{"/", "/ui/app.js", "/nope"} {
		resp, err := http.Get(e.srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()

		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: got %d, want 404", path, resp.StatusCode)
		}

		if !strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Errorf("%s: missing CSP", path)
		}
	}
}

func TestCLIApproveRevokeForget(t *testing.T) {
	e := newTestEnv(t)
	t.Setenv("THYRA_URL", e.srv.URL)
	t.Setenv("THYRA_ADMIN_TOKEN", testAdminToken)

	cfg := filepath.Join(t.TempDir(), "node.yaml")
	if err := os.WriteFile(cfg, []byte("version: v1alpha1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := dispatch([]string{"approve", testUUID, "--config", cfg, "--token-sha256", HashToken(testNodeToken), "--ttl", "30m"}); err != nil {
		t.Fatal(err)
	}

	if m := e.store.List(); len(m) != 1 || m[0].State != StateApproved {
		t.Fatalf("after approve: %+v", m)
	}

	if err := dispatch([]string{"revoke", testUUID}); err != nil {
		t.Fatal(err)
	}

	if m := e.store.List(); m[0].State != StatePending {
		t.Fatalf("after revoke: %+v", m)
	}

	if err := dispatch([]string{"forget", testUUID}); err != nil {
		t.Fatal(err)
	}

	if m := e.store.List(); len(m) != 0 {
		t.Fatalf("after forget: %+v", m)
	}

	if err := dispatch([]string{"machines", "--token", "wrong"}); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("wrong token: got %v", err)
	}
}

func TestPrintMachines(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	var buf bytes.Buffer
	printMachines(&buf, []Machine{
		{UUID: testUUID, State: StatePending, Serial: "SN1", MAC: "02:00:00:aa:bb:cc", FirstSeen: now.Add(-5 * time.Minute), LastSeen: now.Add(-10 * time.Second), Requests: 3, TokenMismatches: 2, Reenrol: true},
		{UUID: "00000000-0000-0000-0000-000000000000", State: StateApproved, ApprovedUntil: now.Add(90 * time.Minute)},
	}, now)

	out := buf.String()
	for _, want := range []string{"UUID", "pending", "5m ago", "10s ago", "2 wrong token(s)", "asked again", "no token", "approved", "expires in 1h30m0s"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
