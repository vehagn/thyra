package rollout

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/vehagn/thyra/thyra/render"
)

// ErrAlreadyBootstrapped means a control plane already has etcd members.
var ErrAlreadyBootstrapped = errors.New("etcd is already bootstrapped")

// Bootstrapper starts etcd, once, on the first control plane in machines/ (by file name).
//
// Bootstrapping twice starts a second etcd cluster, so it is careful: every control plane
// that answers is asked for etcd members first, and one that doesn't answer stops it,
// unless AllowUnreachable says those machines are known not to be installed yet. Talos
// itself refuses on a machine whose etcd data directory isn't empty.
type Bootstrapper struct {
	Machines         Machines
	AllowUnreachable bool
	Log              *slog.Logger
	// Interval and Timeout pace the wait for the first member. Default 5s and 10m.
	Interval, Timeout time.Duration
	// Wait is how long control planes that don't answer are asked again before
	// Bootstrap gives up on them: a machine that was just installed is rebooting.
	Wait time.Duration
}

// Bootstrap returns the machine it bootstrapped. Already bootstrapped is
// ErrAlreadyBootstrapped, with the members.
func (b *Bootstrapper) Bootstrap(ctx context.Context, inv *render.Inventory) (string, error) {
	var (
		first       *render.Machine
		unreachable []string
		patience    = time.Now().Add(b.Wait)
	)

	// A machine that was just installed reboots, and is away for a minute or so:
	// asking again beats telling the operator to pass --allow-unreachable.
	for {
		var (
			retry bool
			err   error
		)

		if first, unreachable, retry, err = b.survey(ctx, inv); err != nil {
			return "", err
		}

		if len(unreachable) == 0 || b.AllowUnreachable || !retry || !time.Now().Before(patience) {
			break
		}

		b.log().Info("waiting for control planes to answer; if they are not installed yet, stop and bootstrap with --allow-unreachable",
			"machines", strings.Join(unreachable, ", "), "until", patience.Format(time.TimeOnly))

		if err := sleep(ctx, b.interval()); err != nil {
			return "", err
		}
	}

	switch {
	case first == nil:
		return "", fmt.Errorf("no control plane answers (%s)", strings.Join(unreachable, ", "))
	case len(unreachable) > 0 && !b.AllowUnreachable:
		verb := "don't"
		if len(unreachable) == 1 {
			verb = "doesn't"
		}

		return "", fmt.Errorf("%s %s answer, so it can't be checked that none of them runs etcd already; "+
			"if they are not installed yet, bootstrap with --allow-unreachable", strings.Join(unreachable, ", "), verb)
	}

	node, err := b.Machines.Node(ctx, first.Address)
	if err != nil {
		return "", err
	}
	defer node.Close()

	b.log().Info("bootstrapping etcd", "machine", first.Name)

	deadline := time.Now().Add(b.timeout())

	for {
		err := node.Bootstrap(ctx)

		switch {
		case err == nil:
			return first.Name, b.wait(ctx, node, deadline)
		case status.Code(err) == codes.AlreadyExists:
			return "", fmt.Errorf("%w: %s says its etcd data directory is not empty", ErrAlreadyBootstrapped, first.Name)
		}

		// "bootstrap is not available yet", "time is not in sync yet": the machine is
		// still starting. Unavailable: it answered once its install showed, and then
		// rebooted (seen in CI).
		if code := status.Code(err); code != codes.FailedPrecondition && code != codes.Unavailable || time.Now().After(deadline) {
			return "", fmt.Errorf("bootstrap %s: %w", first.Name, err)
		}

		b.log().Info("not ready to bootstrap yet", "machine", first.Name, "err", err)

		if err := sleep(ctx, b.interval()); err != nil {
			return "", err
		}
	}
}

// survey asks every control plane for its etcd members. It returns the first one that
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

		members, err := b.members(ctx, m.Address)

		switch {
		case err == nil && len(members) > 0:
			return nil, nil, false, fmt.Errorf("%w: %s has members %s", ErrAlreadyBootstrapped, m.Name, strings.Join(members, ", "))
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
			b.log().Info("etcd is up", "members", members)

			return nil
		}

		if time.Now().After(deadline) {
			return fmt.Errorf("bootstrapped, but etcd lists no members after %s: %v", b.timeout(), err)
		}

		if err := sleep(ctx, b.interval()); err != nil {
			return err
		}
	}
}

func (b *Bootstrapper) members(ctx context.Context, addr string) ([]string, error) {
	node, err := b.Machines.Node(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer node.Close()

	if _, err := node.Version(ctx); err != nil {
		return nil, err
	}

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

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
