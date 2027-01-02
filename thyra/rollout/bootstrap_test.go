package rollout

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/render"
)

func bootstrapFixture() (*fakeMachines, *render.Inventory, *[]string) {
	events := &[]string{}
	f := &fakeMachines{live: map[string][]byte{}, version: map[string]string{}, boots: map[string]int{}, etcd: map[string]bool{}, events: events}
	inv := &render.Inventory{Machines: []render.Machine{
		{Name: "node-1", Role: render.RoleControlPlane, Address: "192.0.2.11"},
		{Name: "node-2", Role: render.RoleControlPlane, Address: "192.0.2.12"},
		{Name: "node-3", Role: render.RoleWorker, Address: "192.0.2.13"},
	}}

	return f, inv, events
}

func TestBootstrap(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["192.0.2.11"] = nil
	f.live["192.0.2.12"] = nil

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	name, err := b.Bootstrap(context.Background(), inv)
	if err != nil || name != "node-1" {
		t.Fatalf("bootstrap: %q %v", name, err)
	}

	if !slices.Equal(*events, []string{"bootstrap 192.0.2.11"}) {
		t.Fatalf("events %v", *events)
	}

	// Again: etcd runs, so no.
	if _, err := b.Bootstrap(context.Background(), inv); !errors.Is(err, ErrAlreadyBootstrapped) {
		t.Fatalf("second bootstrap: %v", err)
	}
}

func TestBootstrapUnreachable(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["192.0.2.12"] = nil // node-1 doesn't answer

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	if _, err := b.Bootstrap(context.Background(), inv); err == nil || len(*events) != 0 {
		t.Fatalf("bootstrapped with a control plane node unaccounted for: %v %v", err, *events)
	}

	inv.Machines = inv.Machines[1:]

	if name, err := b.Bootstrap(context.Background(), inv); err != nil || name != "node-2" {
		t.Fatalf("bootstrap: %q %v", name, err)
	}
}

// With a snapshot, etcd starts with that. A machine that isn't ready yet gets all of it again.
func TestBootstrapFromSnapshot(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["192.0.2.11"] = nil
	f.live["192.0.2.12"] = nil
	f.refuse = 2

	file := filepath.Join(t.TempDir(), "etcd.snapshot")
	if err := os.WriteFile(file, []byte("yesterday"), 0o600); err != nil {
		t.Fatal(err)
	}

	b := &Bootstrapper{Machines: f, Snapshot: file, Interval: time.Millisecond}

	if on, err := b.Running(context.Background(), inv); on != "" || err != nil {
		t.Fatalf("running on %q before the start: %v", on, err)
	}

	if name, err := b.Bootstrap(context.Background(), inv); err != nil || name != "node-1" {
		t.Fatalf("bootstrap: %q %v", name, err)
	}

	if !slices.Equal(*events, []string{"bootstrap 192.0.2.11 from yesterday"}) {
		t.Fatalf("events %v", *events)
	}

	if on, err := b.Running(context.Background(), inv); on != "node-1" || err != nil {
		t.Fatalf("running on %q after the start: %v", on, err)
	}
}

func TestBootstrapElsewhere(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["192.0.2.11"] = nil
	f.live["192.0.2.12"] = nil
	f.etcd["192.0.2.12"] = true

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	_, err := b.Bootstrap(context.Background(), inv)
	if !errors.Is(err, ErrAlreadyBootstrapped) || !strings.HasSuffix(err.Error(), " on node-2") || len(*events) != 0 {
		t.Fatalf("bootstrap next to a running etcd: %v %v", err, *events)
	}
}

// A machine that reboots after its install answers a little later: Bootstrap waits for it.
func TestBootstrapWaits(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["192.0.2.12"] = nil // node-1 doesn't answer yet

	go func() {
		time.Sleep(20 * time.Millisecond)
		f.mu.Lock()
		f.live["192.0.2.11"] = nil
		f.mu.Unlock()
	}()

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond, Wait: 5 * time.Second}

	name, err := b.Bootstrap(context.Background(), inv)
	if err != nil || name != "node-1" {
		t.Fatalf("bootstrap: %q %v (%v)", name, err, *events)
	}
}

// A machine that answered once its install showed can still reboot before the bootstrap
// (seen in CI): connection refused is asked again, as "not ready yet" is.
func TestBootstrapRebooting(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["192.0.2.11"] = nil
	f.live["192.0.2.12"] = nil
	f.refuse = 3

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	name, err := b.Bootstrap(context.Background(), inv)
	if err != nil || name != "node-1" || !slices.Equal(*events, []string{"bootstrap 192.0.2.11"}) {
		t.Fatalf("bootstrap: %q %v (%v)", name, err, *events)
	}
}
