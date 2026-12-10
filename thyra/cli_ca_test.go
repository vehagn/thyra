package main

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A client trusts a self-signed Thyra only when given its CA.
func TestClientTrustsTestCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	ca := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}

	plain, err := clientTransport("")
	if err != nil {
		t.Fatal(err)
	}

	if _, err := (&http.Client{Transport: plain}).Get(srv.URL); err == nil {
		t.Fatal("trusted a self-signed server without its CA")
	}

	trusting, err := clientTransport(ca)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := (&http.Client{Transport: trusting}).Get(srv.URL)
	if err != nil {
		t.Fatalf("with the CA: %v", err)
	}
	resp.Body.Close()

	if _, err := clientTransport(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("a missing CA file is not an error")
	}
}
