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

	if err := portFree(context.Background(), port); err == nil || !strings.Contains(err.Error(), "another program on this machine uses port") {
		t.Errorf("a port in use: %v", err)
	}

	l.Close()

	if err := portFree(context.Background(), port); err != nil {
		t.Errorf("a free port: %v", err)
	}
}

// A default thyra offers is a port nothing here holds: the next one up when it is taken.
func TestFreePort(t *testing.T) {
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	_, port, _ := net.SplitHostPort(l.Addr().String())

	got := freePort(port)
	if got == port || portTaken(got) {
		t.Errorf("freePort(%s) = %s, which is taken", port, got)
	}

	if got := freePort("x"); got != "x" {
		t.Errorf("not a port: %s", got)
	}
}

// This machine's addresses leave out loopback, and the guess for Thyra's URL is one of
// them (or the route's, without any).
func TestLocalAddresses(t *testing.T) {
	addrs := localAddresses()
	for _, a := range addrs {
		if strings.HasPrefix(a.ip, "127.") {
			t.Errorf("loopback listed: %+v", a)
		}
	}

	if got := localAddress(); net.ParseIP(got) == nil {
		t.Errorf("localAddress() = %q", got)
	}
}
