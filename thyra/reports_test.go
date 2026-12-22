package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/siderolabs/siderolink/api/events"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"
)

// Talos sends what it does to Thyra's own port, in clear text. Thyra hears from it that a
// machine stopped, and keeps one that goes on from sending more before it has its config. Its
// API is on that port too, over TLS only.
func TestReports(t *testing.T) {
	e := newTestEnv(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	api, sent := split(l, log)

	tls := httptest.NewUnstartedServer(e.srv.Config.Handler)
	tls.Listener.Close()
	tls.Listener = api
	tls.StartTLS()
	t.Cleanup(tls.Close)

	r := newReports(e.store, log)
	t.Cleanup(r.Stop)

	go func() { _ = r.Serve(sent) }()

	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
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

	https := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, tls.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testAdminToken)

		resp, err := tls.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()

		out, _ := io.ReadAll(resp.Body)

		return resp.StatusCode, string(out)
	}

	stopped := func() map[string]time.Time {
		var list machineList
		if _, body := https("GET", "/v1/machines", ""); json.Unmarshal([]byte(body), &list) != nil {
			t.Fatalf("not a list of machines: %s", body)
		}

		return list.Stopped
	}

	for _, phase := range []string{"dashboard", "haltIfInstalled"} {
		if len(stopped()) != 0 {
			t.Errorf("before %s: %v stopped", phase, stopped())
		}

		if err := send(phase, 10*time.Second); err != nil {
			t.Fatal(err)
		}
	}

	if at := stopped()["127.0.0.1"]; !at.Equal(e.now) {
		t.Errorf("stopped: %v, want this machine", stopped())
	}

	// Restarted, and past that. No answer until it has its config.
	if err := send("config", 1500*time.Millisecond); err == nil {
		t.Error("the machine may go on with what it sends, without its config")
	}

	if len(stopped()) != 0 {
		t.Errorf("%v stopped, but it goes on", stopped())
	}

	https("PUT", approvePath(testUUID, testNodeToken), "machine: {}\n")

	if code, body := https("GET", "/v1/config?uuid="+testUUID+"&token="+testNodeToken, ""); code != http.StatusOK {
		t.Fatalf("no config: %d %s", code, body)
	}

	if err := send("config", 10*time.Second); err != nil {
		t.Errorf("it has its config: %v", err)
	}

	// Nothing of the API in clear text, by either version of HTTP.
	var h2 http.Protocols

	h2.SetUnencryptedHTTP2(true)

	for name, c := range map[string]*http.Client{"HTTP/1.1": {}, "HTTP/2": {Transport: &http.Transport{Protocols: &h2}}} {
		resp, err := c.Get("http://" + l.Addr().String() + "/healthz")
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		if strings.Contains(string(body), "ok") || resp.StatusCode < 400 {
			t.Errorf("%s in clear text: %d %s", name, resp.StatusCode, body)
		}
	}
}

func TestReportsTo(t *testing.T) {
	for url, want := range map[string]string{
		"https://192.0.2.5:8443":    "192.0.2.5:8443",
		"https://thyra.example.com": "thyra.example.com:443",
		"https://[2001:db8::5]:44/": "[2001:db8::5]:44",
	} {
		if got, err := reportsTo(url); err != nil || got != want {
			t.Errorf("%s: %s, %v, want %s", url, got, err, want)
		}
	}
}

// An ISO has its machine report to Thyra. One from before that is still current, as it may be
// on a boot medium.
func TestISOReports(t *testing.T) {
	b := newLab(t, false, 0).bootstrapper("thyra bootstrap")
	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	// The imager, which puts what it is asked for in the ISO.
	engine := filepath.Join(t.TempDir(), "engine")
	if err := os.WriteFile(engine, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"${5%:/out}/metal-amd64.iso\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CONTAINER_CLI", engine)

	ctx, spec, dir := context.Background(), &b.inv.Spec, b.w.ClusterDir()

	iso, err := buildISO(ctx, b.w, spec, dir, "node-1", "")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.events.sink=192.0.2.5:8443\n") {
		t.Errorf("the ISO doesn't have the machine report to Thyra:\n%s", data)
	}

	before, err := isoBuild(ctx, b.w, spec, dir, "node-1")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso + ".inputs"); strings.TrimSpace(string(data)) != isoInputs(b.w, before) {
		t.Error("the fingerprint has what the ISO reports to in it: ISOs from before are built again")
	}

	if current, err := isoCurrent(ctx, b.w, spec, dir, "node-1", iso); err != nil || !current {
		t.Errorf("a new ISO is current: %v, %v", current, err)
	}
}

// Bootstrap says of each machine that stopped why, and what to do, once each time it stops.
func TestSayStopped(t *testing.T) {
	l := newCluster(t, false, 1, 1)

	b := l.bootstrapper("thyra bootstrap")
	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	out := captureUI(t)

	const (
		old   = "The machine at 192.0.2.109 stopped, since there's an old install on one of its disks"
		order = "node-1 started from its boot medium instead of the disk it's installed on"
	)

	l.store.MarkStopped("192.0.2.109")

	for i, step := range []struct {
		do         func()
		old, order int
	}{
		{func() {}, 1, 0},
		{func() {}, 1, 0},
		{func() { l.store.MarkStopped(l.machines[0].address) }, 1, 1},
		{func() { l.now = l.now.Add(time.Minute); l.store.MarkStopped("192.0.2.109") }, 2, 1},
		{func() { l.store.UnmarkStopped("192.0.2.109") }, 2, 1},
	} {
		step.do()

		if _, err := b.pending(); err != nil {
			t.Fatal(err)
		}

		if o, r := strings.Count(out.String(), old), strings.Count(out.String(), order); o != step.old || r != step.order {
			t.Errorf("step %d: said %d and %d times, want %d and %d:\n%s", i, o, r, step.old, step.order, out)
		}

		// It could be one of the cluster's at an address that Thyra doesn't know it by.
		if n := strings.Count(out.String(), "If it's one of the cluster's machines, take the medium out"); n != step.old {
			t.Errorf("step %d: said %d times not to wipe one of the cluster's, want %d:\n%s", i, n, step.old, out)
		}
	}
}
