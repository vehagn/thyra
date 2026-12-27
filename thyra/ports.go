package main

import (
	"net"
	"strconv"

	"github.com/vehagn/thyra/thyra/ui"
)

// portTaken reports whether another program listens on port here.
func portTaken(port string) bool {
	l, err := net.Listen("tcp", ":"+port)
	if err != nil {
		return true
	}

	_ = l.Close()

	return false
}

// freePort is port when nothing here listens on it, else the next free one above it,
// so that a default thyra offers is one that works. It gives port back when it finds
// none in the next hundred.
func freePort(port string) string {
	n, err := strconv.Atoi(port)
	if err != nil {
		return port
	}

	for p := n; p < n+100 && p < 65536; p++ {
		if s := strconv.Itoa(p); !portTaken(s) {
			return s
		}
	}

	return port
}

// freePortSaid is freePort, saying so when the port it gives isn't the one asked for.
func freePortSaid(port, what string) string {
	free := freePort(port)
	if free != port {
		ui.Info("Another program on this machine uses port %s, so %s gets %s instead", port, what, free)
	}

	return free
}
