package main

import (
	"context"
	"net"
	"strings"
	"testing"
)

// A port another program holds is an error that says so, before zot is started; a free
// one is fine.
func TestPortFree(t *testing.T) {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}

	_, port, _ := net.SplitHostPort(l.Addr().String())

	if err := portFree(context.Background(), port); err == nil || !strings.Contains(err.Error(), "taken") {
		t.Errorf("a port in use: %v", err)
	}

	l.Close()

	if err := portFree(context.Background(), port); err != nil {
		t.Errorf("a free port: %v", err)
	}
}
