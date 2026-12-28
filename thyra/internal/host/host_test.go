package host

import (
	"net"
	"strings"
	"testing"
)

// A default thyra offers is a port nothing here holds: the next one up when it is taken.
func TestFreePort(t *testing.T) {
	t.Parallel()

	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	_, port, _ := net.SplitHostPort(l.Addr().String())

	got := freePort(port)
	if got == port || taken(got) {
		t.Errorf("freePort(%s) = %s, which is taken", port, got)
	}

	if got := freePort("x"); got != "x" {
		t.Errorf("not a port: %s", got)
	}
}

// This machine's addresses leave out loopback, and the guess for Thyra's URL is one of
// them (or the route's, without any).
func TestLocalAddresses(t *testing.T) {
	t.Parallel()

	addrs := addresses()
	for _, a := range addrs {
		if strings.HasPrefix(a.ip, "127.") {
			t.Errorf("loopback listed: %+v", a)
		}
	}

	if got := Address(); net.ParseIP(got) == nil {
		t.Errorf("localAddress() = %q", got)
	}
}
