package enrol

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/siderolabs/siderolink/api/events"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/vehagn/thyra/thyra/keys"
)

// Talos sends what it does to Thyra's own port, in clear text. Thyra hears from it that a
// machine stopped, and keeps one that goes on from sending more before it has its config. Its
// API is on that port too, over TLS only.
func TestReports(t *testing.T) {
	t.Parallel()

	e := newTestEnv(t)
	dir, addr := t.TempDir(), freeAddress(t)

	if err := keys.PrivateCA(dir, keys.DefaultKeyType, "127.0.0.1"); err != nil {
		t.Fatal(err)
	}

	srv := &Server{Store: e.store, Log: slog.New(slog.DiscardHandler)}

	stop, err := srv.Start(addr, filepath.Join(dir, keys.ServerCert), filepath.Join(dir, keys.ServerKey))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := srv.Start(addr, filepath.Join(dir, keys.ServerCert), filepath.Join(dir, keys.ServerKey)); !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("a second one on the same port: %v", err)
	}

	pem, err := os.ReadFile(filepath.Join(dir, keys.CACert))
	if err != nil {
		t.Fatal(err)
	}

	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem)

	https := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots}}}

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	talos := events.NewEventSinkServiceClient(conn)

	// send is what a machine does as it comes to a phase of its boot, for as long as within.
	send := func(phase string, within time.Duration) error {
		data, err := anypb.New(&machine.PhaseEvent{Phase: phase, Action: machine.PhaseEvent_START})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(t.Context(), within)
		defer cancel()

		_, err = talos.Publish(ctx, &events.EventRequest{Data: data})

		return err
	}

	for _, phase := range []string{"dashboard", "haltIfInstalled"} {
		if len(e.store.Stopped()) != 0 {
			t.Errorf("before %s: %v stopped", phase, e.store.Stopped())
		}

		if err := send(phase, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}

	if at := e.store.Stopped()["127.0.0.1"]; !at.Equal(e.now) {
		t.Errorf("stopped: %v, want this machine", e.store.Stopped())
	}

	// Restarted, and past that. No answer until it has its config.
	if err := send("config", 1500*time.Millisecond); err == nil {
		t.Error("the machine may go on with what it sends, without its config")
	}

	if len(e.store.Stopped()) != 0 {
		t.Errorf("%v stopped, but it goes on", e.store.Stopped())
	}

	e.approve(testUUID, "machine: {}\n")

	resp, err := https.Get("https://" + addr + "/v1/config?uuid=" + testUUID + "&token=" + testNodeToken)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("no config: %d", resp.StatusCode)
	}

	if err := send("config", 10*time.Second); err != nil {
		t.Errorf("it has its config: %v", err)
	}

	// Nothing of the API in clear text, by either version of HTTP.
	var h2 http.Protocols

	h2.SetUnencryptedHTTP2(true)

	for name, c := range map[string]*http.Client{"HTTP/1.1": {}, "HTTP/2": {Transport: &http.Transport{Protocols: &h2}}} {
		resp, err := c.Get("http://" + addr + "/v1/config?uuid=" + testUUID)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		resp.Body.Close()

		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnsupportedMediaType {
			t.Errorf("%s in clear text: %d", name, resp.StatusCode)
		}
	}

	stop()

	if _, err := net.Dial("tcp", addr); err == nil {
		t.Error("it still listens once it's stopped")
	}
}

// A machine that restarts while its report waits doesn't leave the old one behind, and strangers
// can't pile them up.
func TestReportsHeld(t *testing.T) {
	t.Parallel()

	r := &reports{held: map[string]context.CancelCauseFunc{}}

	first, doneFirst, err := r.hold(t.Context(), "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}

	second, doneSecond, err := r.hold(t.Context(), "192.0.2.1")
	if err != nil || first.Err() == nil || second.Err() != nil {
		t.Fatalf("the first: %v, the second: %v (%v)", first.Err(), second.Err(), err)
	}

	doneFirst()

	for i := 1; i < maxHeld; i++ {
		if _, _, err := r.hold(t.Context(), fmt.Sprint("another ", i)); err != nil {
			t.Fatal(err)
		}
	}

	if _, _, err := r.hold(t.Context(), "one more"); err == nil {
		t.Errorf("%d reports wait", len(r.held))
	}

	doneSecond()

	if _, _, err := r.hold(t.Context(), "one more"); err != nil {
		t.Error(err)
	}
}

// freeAddress is an address on this machine that nothing listens on.
func freeAddress(t *testing.T) string {
	t.Helper()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	return l.Addr().String()
}

func TestReportsTo(t *testing.T) {
	t.Parallel()

	for url, want := range map[string]string{
		"https://192.0.2.5:8443":    "192.0.2.5:8443",
		"https://thyra.example.com": "thyra.example.com:443",
		"https://[2001:db8::5]:44/": "[2001:db8::5]:44",
	} {
		if got, err := ReportsTo(url); err != nil || got != want {
			t.Errorf("%s: %s, %v, want %s", url, got, err, want)
		}
	}
}
