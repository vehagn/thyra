package main

import (
	"net/http"
	"strings"
	"testing"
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
