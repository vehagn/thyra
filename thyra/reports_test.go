package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/siderolabs/siderolink/api/events"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/bootmedium"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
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

	srv := &Server{store: e.store, log: slog.New(slog.DiscardHandler)}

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

	// The imager, which puts what it is asked for in the ISO. We first ask the engine if it runs.
	engine := filepath.Join(t.TempDir(), "engine")
	writeScript(t, engine, `case $1 in
info | rm) ;;
create) echo 123 ;;
cp) printf '\050\265\057\375%s' "$2" > "$3" ;;
*)
  printf '%s\n' "$@" > "${5%:/out}/metal-amd64.iso"
  for a; do case $a in *:/usr/install/*:ro) cp "${a%%:*}" "$INITRAMFS" ;; esac; done
  ;;
esac`)

	initramfs := filepath.Join(t.TempDir(), "initramfs")
	t.Setenv("INITRAMFS", initramfs)

	t.Setenv("CONTAINER_CLI", engine)

	ctx, spec, dir := context.Background(), &b.inv.Spec, b.w.ClusterDir()

	iso, err := buildISO(ctx, b.w, spec, dir, "node-1", "")
	if err != nil {
		t.Fatal(err)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.events.sink=192.0.2.5:8443\n") {
		t.Errorf("the ISO doesn't have the machine report to Thyra:\n%s", data)
	}

	if data, _ := os.ReadFile(iso); !strings.Contains(string(data), "\n--extra-kernel-arg\ntalos.hostname=node-1-boot-iso\n") {
		t.Errorf("the ISO doesn't say which machine it's for:\n%s", data)
	}

	if bootmedium.Ready("amd64") == nil { // else we've only warned
		data, _ := os.ReadFile(iso)
		if !strings.Contains(string(data), "\n--extra-kernel-arg\n"+bootmedium.KernelArg+"\n") {
			t.Errorf("the ISO doesn't have the machine ask what to do once it's installed:\n%s", data)
		}

		// Talos's own comes first, since the imager looks there for its kernel modules. Ours has the token.
		token, err := b.w.NodeToken("node-1")
		if err != nil {
			t.Fatal(err)
		}

		data, _ = os.ReadFile(initramfs)

		ours, ok := bytes.CutPrefix(data, []byte("\x28\xb5\x2f\xfd123:/usr/install/amd64/initramfs.xz"))

		z, err := zstd.NewReader(bytes.NewReader(ours))
		if err != nil {
			t.Fatal(err)
		}
		defer z.Close()

		if archive, err := io.ReadAll(z); !ok || err != nil || !bytes.HasPrefix(archive, []byte("070701")) || !bytes.Contains(archive, []byte(token)) {
			t.Errorf("the ISO has another initramfs, of %d bytes: %v", len(data), err)
		}

		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(iso), "*initramfs*")); len(left) > 0 {
			t.Errorf("it left %s behind", left)
		}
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
	b.pending()

	if out.Len() > 0 {
		t.Errorf("it may still ask what to do, but we said\n%s", out)
	}

	later := func() { l.now = l.now.Add(stoppedFor) }
	later()

	for i, step := range []struct {
		do         func()
		old, order int
	}{
		{func() {}, 1, 0},
		{func() {}, 1, 0},
		{func() { l.store.MarkStopped(l.machines[0].address); later() }, 1, 1},
		{func() { l.now = l.now.Add(time.Minute); l.store.MarkStopped("192.0.2.109"); later() }, 2, 1},
		{func() { l.store.UnmarkStopped("192.0.2.109") }, 2, 1},
	} {
		step.do()

		b.pending()

		if o, r := strings.Count(out.String(), old), strings.Count(out.String(), order); o != step.old || r != step.order {
			t.Errorf("step %d: said %d and %d times, want %d and %d:\n%s", i, o, r, step.old, step.order, out)
		}

		// It could be one of the cluster's at an address that Thyra doesn't know it by.
		if n := strings.Count(out.String(), "If it's one of the cluster's machines, take the medium out"); n != step.old {
			t.Errorf("step %d: said %d times not to wipe one of the cluster's, want %d:\n%s", i, n, step.old, out)
		}
	}
}

func TestMediumHostname(t *testing.T) {
	long := strings.Repeat("a", 53)

	for name, want := range map[string]string{
		"node-1":           "node-1-boot-iso",
		sharedToken:        "thyra-boot-iso",
		long + "-and-more": long + "-boot-iso", // up to 63, and no two dashes in a row
	} {
		if got := mediumHostname(name); got != want || len(got) > 63 {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
}

// A machine waits as long as its Machine says, else as long as the Cluster does.
func TestWaitForThyra(t *testing.T) {
	l := newCluster(t, false, 1, 1)
	b := l.bootstrapper("thyra bootstrap")
	dir, spec := b.w.ClusterDir(), &v1alpha1.ClusterSpec{}

	check := func(when, want string) {
		t.Helper()

		got := ""
		if d, err := waitForThyra(b.w, spec, dir, "node-1"); err != nil {
			t.Fatal(err)
		} else if d != nil {
			got = time.Duration(*d).String()
		}

		if got != want {
			t.Errorf("%s: %q, want %q", when, got, want)
		}
	}

	check("nobody says", "")

	minutes := v1alpha1.Duration(3 * time.Minute)
	spec.Enrolment.WaitForThyra = &minutes

	check("the Cluster says", "3m0s")

	file := filepath.Join(dir, render.MachinesFolder, "node-1.yaml")

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(file, bytes.Replace(data, []byte("spec:\n"), []byte("spec:\n  waitForThyra: 0\n"), 1), 0o644); err != nil {
		t.Fatal(err)
	}

	check("the Machine says", "0s")
}
