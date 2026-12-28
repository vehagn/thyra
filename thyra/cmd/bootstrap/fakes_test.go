package bootstrap

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/vehagn/thyra/thyra/gates"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/state"
)

const (
	uuid1 = "03000200-0400-0500-0006-000700080001"
	uuid2 = "03000200-0400-0500-0006-000700080002"
	uuid3 = "4c4c4544-0042-3510-8052-b4c04f4d3233"
)

// fakeNode is a machine for the tests to build on, that does nothing.
type fakeNode struct{}

func (fakeNode) Version(context.Context) (string, error) { return "v1.14.7", nil }

func (fakeNode) UUID(context.Context) (string, error) { return "", nil }

func (fakeNode) DryRun(context.Context, []byte) (bool, error) { return false, nil }

func (fakeNode) KubernetesVersion(context.Context) (string, error) {
	return render.DefaultKubernetesVersion(), nil
}

func (fakeNode) Config(context.Context) ([]byte, error) { return nil, nil }

func (fakeNode) Compare(context.Context, []byte) (render.Change, error) {
	return render.Change{}, nil
}

func (fakeNode) Try(context.Context, []byte, time.Duration) error {
	return errors.New("no tries here")
}

func (fakeNode) Apply(context.Context, []byte) error { return nil }

func (fakeNode) BootID(context.Context) (string, error) { return "boot", nil }

func (fakeNode) Pull(context.Context, string) error { return errors.New("no upgrades here") }

func (fakeNode) Install(context.Context, string) error { return errors.New("no upgrades here") }

func (fakeNode) Restart(context.Context, bool) error { return errors.New("no upgrades here") }

func (fakeNode) Ready(context.Context) (string, error) { return "", nil }

func (fakeNode) Extensions(context.Context) ([]string, error) { return nil, nil }

func (fakeNode) EtcdMembers(context.Context) ([]string, error) { return nil, errors.New("no etcd") }

func (fakeNode) Bootstrap(context.Context) error { return errors.New("no bootstrap here") }

func (fakeNode) Restore(context.Context, io.Reader) error { return errors.New("no restore here") }

func (fakeNode) Close() error { return nil }

type passGates struct{}

func (passGates) Check(_ context.Context, gs []gates.Gate) []state.GateResult {
	out := []state.GateResult{}
	for _, g := range gs {
		out = append(out, state.GateResult{Name: g.Name, Kind: g.Type, OK: true})
	}

	return out
}
