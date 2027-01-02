package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/vehagn/thyra/thyra/render"
)

// ErrAlreadyBootstrapped means a control plane node already has etcd members.
var ErrAlreadyBootstrapped = errors.New("etcd has already been started")

// Bootstrapper starts etcd, once, on the first control plane node in machines/ (by file name).
//
// Bootstrapping twice starts a second etcd cluster, so it is careful: every control plane node
// that answers is asked for etcd members first, and one that doesn't answer stops it. Talos
// itself refuses on a machine whose etcd data directory isn't empty.
type Bootstrapper struct {
	Machines Machines
	// Snapshot is a file from Snapshotter. With one, etcd starts with what is in there.
	Snapshot string
	Log      *slog.Logger
	// Interval and Timeout pace the wait for the first member. Default 5s and 10m.
	Interval, Timeout time.Duration
	// Wait is how long control plane nodes that don't answer are asked again before
	// Bootstrap gives up on them: a machine that was just installed is rebooting.
	Wait time.Duration
}

// Bootstrap returns the machine it bootstrapped. Already bootstrapped is
// ErrAlreadyBootstrapped, with the control plane node that says so.
func (b *Bootstrapper) Bootstrap(ctx context.Context, inv *render.Inventory) (string, error) {
	var (
		first       *render.Machine
		unreachable []string
		patience    = time.Now().Add(b.Wait)
	)

	// A machine that was just installed reboots, and is away for a minute or so:
	// so ask again for a while.
	for {
		var (
			retry bool
			err   error
		)

		if first, unreachable, retry, err = b.survey(ctx, inv); err != nil {
			return "", err
		}

		if len(unreachable) == 0 || !retry || !time.Now().Before(patience) {
			break
		}

		b.log().Info("waiting for control plane nodes to answer",
			"machines", strings.Join(unreachable, ", "), "until", patience.Format(time.TimeOnly))

		if err := Sleep(ctx, b.interval()); err != nil {
			return "", err
		}
	}

	switch {
	case first == nil:
		return "", fmt.Errorf("no control plane node answers (%s)", strings.Join(unreachable, ", "))
	case len(unreachable) > 0:
		dont, them := "don't", "them"
		if len(unreachable) == 1 {
			dont, them = "doesn't", "it"
		}

		return "", fmt.Errorf("%s %s answer, and might already be running etcd. Turn %s on, or remove %s from machines/ and commit the change, and then run this again",
			strings.Join(unreachable, ", "), dont, them, them)
	}

	node, err := b.Machines.Node(ctx, first.Address)
	if err != nil {
		return "", err
	}
	defer node.Close()

	b.log().Info("starting etcd", "machine", first.Name)

	deadline := time.Now().Add(b.timeout())

	for {
		err := b.start(ctx, node)

		switch {
		case err == nil:
			return first.Name, b.wait(ctx, node, deadline)
		case status.Code(err) == codes.AlreadyExists:
			return "", fmt.Errorf("%w: %s has its data", ErrAlreadyBootstrapped, first.Name)
		}

		// "bootstrap is not available yet", "time is not in sync yet": the machine is
		// still starting. Unavailable: it answered once its install showed, and then
		// rebooted (seen in CI).
		if code := status.Code(err); code != codes.FailedPrecondition && code != codes.Unavailable || time.Now().After(deadline) {
			return "", fmt.Errorf("couldn't start etcd on %s: %w", first.Name, err)
		}

		b.log().Info("can't start etcd yet, trying again", "machine", first.Name, "err", err)

		if err := Sleep(ctx, b.interval()); err != nil {
			return "", err
		}
	}
}

// start starts etcd on node, new or from the snapshot.
func (b *Bootstrapper) start(ctx context.Context, node Node) error {
	if b.Snapshot == "" {
		return node.Bootstrap(ctx)
	}

	f, err := os.Open(b.Snapshot)
	if err != nil {
		return err
	}
	defer f.Close()

	return node.Restore(ctx, f)
}

// Running is the control plane node that says etcd has been started, or "" if none that answers does.
func (b *Bootstrapper) Running(ctx context.Context, inv *render.Inventory) (string, error) {
	for _, m := range inv.Machines {
		if m.Role != render.RoleControlPlane || m.Address == "" {
			continue
		}

		if members, err := b.members(ctx, m); err == nil && len(members) > 0 {
			return m.Name, nil
		}
	}

	return "", ctx.Err()
}

// survey asks every control plane node for its etcd members. It returns the first one that
// answers and has none, and the ones that don't answer; retry says whether asking again
// could change that (a machine without an address stays unreachable).
func (b *Bootstrapper) survey(ctx context.Context, inv *render.Inventory) (first *render.Machine, unreachable []string, retry bool, err error) {
	for _, m := range inv.Machines {
		if m.Role != render.RoleControlPlane {
			continue
		}

		if m.Address == "" {
			unreachable = append(unreachable, m.Name+" (no address)")

			continue
		}

		members, err := b.members(ctx, m)

		switch {
		case err == nil && len(members) > 0:
			return nil, nil, false, fmt.Errorf("%w on %s", ErrAlreadyBootstrapped, m.Name)
		case errors.Is(err, ErrNotReachable):
			unreachable = append(unreachable, m.Name)
			retry = true

			continue
		}

		if first == nil {
			first = &m
		}
	}

	return first, unreachable, retry, nil
}

// wait waits for etcd to list a member.
func (b *Bootstrapper) wait(ctx context.Context, node Node, deadline time.Time) error {
	for {
		members, err := node.EtcdMembers(ctx)
		if err == nil && len(members) > 0 {
			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("started etcd, but it has no members after %s: %v", b.timeout(), err)
		}

		if err := Sleep(ctx, b.interval()); err != nil {
			return err
		}
	}
}

func (b *Bootstrapper) members(ctx context.Context, m render.Machine) ([]string, error) {
	node, _, err := Reach(ctx, b.Machines, m)
	if err != nil {
		return nil, err
	}
	defer node.Close()

	return node.EtcdMembers(ctx)
}

func (b *Bootstrapper) log() *slog.Logger {
	if b.Log == nil {
		return slog.New(slog.DiscardHandler)
	}

	return b.Log
}

func (b *Bootstrapper) interval() time.Duration {
	if b.Interval == 0 {
		return 5 * time.Second
	}

	return b.Interval
}

func (b *Bootstrapper) timeout() time.Duration {
	if b.Timeout == 0 {
		return 10 * time.Minute
	}

	return b.Timeout
}

// Sleep waits for d, or until ctx is over.
func Sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
