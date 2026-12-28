package host

import (
	"errors"
	"net"
	"net/url"
	"os"
	"strconv"

	"github.com/vehagn/thyra/thyra/ui"
)

// DialError is why a server didn't answer, without the URL that was asked.
func DialError(err error) string {
	if timedOut(err) {
		return "it took too long"
	}

	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}

	if o, ok := errors.AsType[*net.OpError](err); ok {
		err = o.Err
	}

	if s, ok := errors.AsType[*os.SyscallError](err); ok {
		err = s.Err
	}

	return err.Error()
}

// NoAnswer reports whether err means that we never got through to the server, as opposed to an
// answer that we didn't like.
func NoAnswer(err error) bool {
	o, ok := errors.AsType[*net.OpError](err)

	return ok && o.Op == "dial" || timedOut(err)
}

func timedOut(err error) bool {
	n, ok := errors.AsType[net.Error](err)

	return ok && n.Timeout()
}

// taken reports whether another program listens on port here.
func taken(port string) bool {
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
		if s := strconv.Itoa(p); !taken(s) {
			return s
		}
	}

	return port
}

// FreePortSaid is freePort, saying so when the port it gives isn't the one asked for.
func FreePortSaid(port, what string) string {
	free := freePort(port)
	if free != port {
		ui.Info("Another program on this machine uses port %s, so %s gets %s instead", port, what, free)
	}

	return free
}
