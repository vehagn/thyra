package rollout

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/vehagn/thyra/thyra/render"
)

func bootstrapFixture() (*fakeMachines, *render.Inventory, *[]string) {
	events := &[]string{}
	f := &fakeMachines{live: map[string][]byte{}, version: map[string]string{}, boots: map[string]int{}, etcd: map[string]bool{}, events: events}
	inv := &render.Inventory{Machines: []render.Machine{
		{Name: "h5-01", Role: render.RoleControlPlane, Address: "10.0.10.11"},
		{Name: "h5-02", Role: render.RoleControlPlane, Address: "10.0.10.12"},
		{Name: "h5-03", Role: render.RoleWorker, Address: "10.0.10.13"},
	}}

	return f, inv, events
}

func TestBootstrap(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["10.0.10.11"] = nil
	f.live["10.0.10.12"] = nil

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	name, err := b.Bootstrap(context.Background(), inv)
	if err != nil || name != "h5-01" {
		t.Fatalf("bootstrap: %q %v", name, err)
	}

	if !slices.Equal(*events, []string{"bootstrap 10.0.10.11"}) {
		t.Fatalf("events %v", *events)
	}

	// Again: etcd runs, so no.
	if _, err := b.Bootstrap(context.Background(), inv); !errors.Is(err, ErrAlreadyBootstrapped) {
		t.Fatalf("second bootstrap: %v", err)
	}
}

func TestBootstrapUnreachable(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["10.0.10.12"] = nil // h5-01 doesn't answer

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	if _, err := b.Bootstrap(context.Background(), inv); err == nil || len(*events) != 0 {
		t.Fatalf("bootstrapped with a control plane unaccounted for: %v %v", err, *events)
	}

	b.AllowUnreachable = true

	if name, err := b.Bootstrap(context.Background(), inv); err != nil || name != "h5-02" {
		t.Fatalf("bootstrap: %q %v", name, err)
	}
}

func TestBootstrapElsewhere(t *testing.T) {
	f, inv, events := bootstrapFixture()
	f.live["10.0.10.11"] = nil
	f.live["10.0.10.12"] = nil
	f.etcd["10.0.10.12"] = true

	b := &Bootstrapper{Machines: f, Interval: time.Millisecond}

	if _, err := b.Bootstrap(context.Background(), inv); !errors.Is(err, ErrAlreadyBootstrapped) || len(*events) != 0 {
		t.Fatalf("bootstrap next to a running etcd: %v %v", err, *events)
	}
}
