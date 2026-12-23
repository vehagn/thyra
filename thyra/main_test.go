package main

import (
	"context"
	"os"
	"testing"
)

// TestMain keeps the tests off the network. What they'd find there isn't theirs to decide, e.g.
// if the Image Factory has an image. Addresses on this machine don't go through the proxy.
func TestMain(m *testing.M) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		_ = os.Setenv(name, "http://127.0.0.1:1")
	}

	os.Exit(m.Run())
}

// writeScript writes a program that a test runs.
func writeScript(t *testing.T, file, script string) {
	t.Helper()

	if err := os.WriteFile(file, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// dispatch runs a command line, as tests do: plain, the error returned.
func dispatch(args []string) error {
	root := newRoot()
	root.SetArgs(args)

	return root.ExecuteContext(context.Background())
}
