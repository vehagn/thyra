package main

import (
	"os"
	"syscall"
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

// writeScript writes a program that a test runs. Nothing else starts in the meantime, since that
// would hold the file open for a moment, and Linux refuses to run it then (text file busy).
func writeScript(t *testing.T, file, script string) {
	t.Helper()

	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()

	if err := os.WriteFile(file, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}
