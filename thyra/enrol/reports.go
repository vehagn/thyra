package enrol

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/url"
	"sync"
	"time"

	"github.com/siderolabs/siderolink/api/events"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	grpcstatus "google.golang.org/grpc/status"

	"github.com/vehagn/thyra/thyra/rollout"
)

// A machine that starts from its boot medium stops there if Talos is on one of its disks
// already (talos.halt_if_installed, which every ISO of Talos has). It never asks for a config,
// and only its screen says why. So Thyra's boot media also have Talos send what it does to
// Thyra (talos.events.sink), and Thyra hears of it.

// ReportsTo is where a machine sends what it does, on Thyra's own port.
func ReportsTo(enrolURL string) (string, error) {
	u, err := url.Parse(enrolURL)
	if err != nil {
		return "", err
	}

	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "443")), nil
}

// reports takes what the machines send.
type reports struct {
	events.UnimplementedEventSinkServiceServer

	store *Store
	log   *slog.Logger

	mu sync.Mutex
	// held has what ends the wait of each report that has no answer yet, by address.
	held map[string]context.CancelCauseFunc
}

// maxHeld bounds the reports that wait for an answer. A machine that gets an error sends the same
// one again.
const maxHeld = 256

var errReplaced = errors.New("the machine has sent another report since")

// hold makes a report wait in place of an earlier one from the same address: that machine has
// restarted since.
func (r *reports) hold(ctx context.Context, addr string) (context.Context, func(), error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if before, ok := r.held[addr]; ok {
		before(errReplaced)
	} else if len(r.held) >= maxHeld {
		return nil, nil, grpcstatus.Error(codes.ResourceExhausted, "too many machines report at once")
	}

	ctx, cancel := context.WithCancelCause(ctx)
	r.held[addr] = cancel

	return ctx, func() {
		r.mu.Lock()
		defer r.mu.Unlock()

		if !errors.Is(context.Cause(ctx), errReplaced) {
			delete(r.held, addr)
		}

		cancel(nil)
	}, nil
}

// newReports is a server for what the machines send: to be served, and stopped.
func newReports(store *Store, log *slog.Logger) *grpc.Server {
	s := grpc.NewServer(grpc.MaxRecvMsgSize(256<<10), grpc.ConnectionTimeout(10*time.Second))
	events.RegisterEventSinkServiceServer(s, &reports{store: store, log: log, held: map[string]context.CancelCauseFunc{}})

	return s
}

// Publish takes one event. Talos sends them in order, each once it has the answer to the one
// before.
func (r *reports) Publish(ctx context.Context, req *events.EventRequest) (*events.EventResponse, error) {
	var phase machine.PhaseEvent

	from, ok := peer.FromContext(ctx)
	if !ok || req.GetData().UnmarshalTo(&phase) != nil || phase.GetAction() != machine.PhaseEvent_START {
		return &events.EventResponse{}, nil
	}

	addr := hostOf(from.Addr.String())

	switch phase.GetPhase() {
	case "haltIfInstalled": // a phase of its boot that is only there if the machine does stop
		r.store.MarkStopped(addr)
		r.log.Warn("the machine stopped, since Talos is already installed on one of its disks", "remote", addr)
	case "config": // the one after that
		r.store.UnmarkStopped(addr)

		ctx, done, err := r.hold(ctx, addr)
		if err != nil {
			return nil, err
		}
		defer done()

		// All this travels in clear text, and a machine that can't fetch its config would send
		// the URL that it tried, with its token. So it waits here until it has its config.
		for asked := r.store.Now().Add(-time.Minute); !r.store.ServedSince(addr, asked); {
			if err := rollout.Sleep(ctx, time.Second); err != nil {
				return nil, err
			}
		}
	}

	return &events.EventResponse{}, nil
}

// split shares l between Thyra's API, which is TLS, and what the machines send, which Talos
// can only do in clear text: HTTP/2, whose first words are always the same.
func split(l net.Listener, log *slog.Logger) (api, sent net.Listener) {
	a, s, done := make(chan net.Conn), make(chan net.Conn), make(chan struct{})

	go func() {
		defer close(done)

		for {
			conn, err := l.Accept()

			switch {
			case errors.Is(err, net.ErrClosed):
				return
			case err != nil: // too many open files, say
				log.Warn("couldn't take a connection", "error", err)
				time.Sleep(time.Second)

				continue
			}

			go func() {
				c, to := &peeked{conn, bufio.NewReader(conn)}, a

				_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
				first, err := c.buf.Peek(3)
				_ = conn.SetReadDeadline(time.Time{})

				if string(first) == "PRI" {
					to = s
				}

				if err == nil {
					select {
					case to <- c:
						return
					case <-done:
					}
				}

				conn.Close()
			}()
		}
	}()

	return &branch{l, a, done}, &branch{l, s, done}
}

// peeked is a connection whose first bytes have been looked at.
type peeked struct {
	net.Conn
	buf *bufio.Reader
}

func (c *peeked) Read(p []byte) (int, error) { return c.buf.Read(p) }

// branch is a listener that gets some of the connections of another one.
type branch struct {
	net.Listener
	conns chan net.Conn
	done  chan struct{}
}

func (b *branch) Accept() (net.Conn, error) {
	select {
	case c := <-b.conns:
		return c, nil
	case <-b.done:
		return nil, net.ErrClosed
	}
}
