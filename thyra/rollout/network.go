package rollout

import (
	"context"
	"errors"
	"fmt"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/vehagn/thyra/thyra/render"
)

// ApplyNetwork gives a machine a config that changes its network, and returns a connection to
// it on the new one: at its address in m, which node needn't have been made for. The machine
// first tries the config, for 60 times every, and keeps it only once it has answered on it for
// 10 times every in a row. If it doesn't, Talos takes the old config back by itself: a mistake
// cuts no machine off.
func ApplyNetwork(ctx context.Context, machines Machines, m render.Machine, node Node, config []byte, every time.Duration) (Node, error) {
	reverts := time.Now().Add(60 * every)

	// An answer that didn't arrive says nothing: the change may have cut it off.
	err := node.Try(ctx, config, 60*every)
	if c := status.Code(err); err != nil && c != codes.Unavailable && c != codes.DeadlineExceeded {
		return nil, err
	}

	for answers := 0; time.Until(reverts) > 5*every; { // the rest is for the last apply
		if err := Sleep(ctx, every); err != nil {
			return nil, err
		}

		var next Node

		if next, err = onTrial(ctx, machines, m, config, 5*every); err != nil {
			answers = 0

			continue
		}

		if answers++; answers == 10 {
			return next, next.Apply(ctx, config)
		}

		next.Close()
	}

	if err == nil {
		err = errors.New("it answered, but not often enough")
	}

	if err := Sleep(ctx, time.Until(reverts)); err != nil {
		return nil, err
	}

	for deadline := time.Now().Add(60 * every); time.Now().Before(deadline); {
		if _, back := node.Version(ctx); back == nil {
			return nil, fmt.Errorf("%s didn't answer at %s with its new network, so it went back to the old one. Nothing has changed (%w)", m.Name, m.Address, err)
		}

		if err := Sleep(ctx, every); err != nil {
			return nil, err
		}
	}

	return nil, fmt.Errorf("%s didn't answer at %s with its new network. Talos should have gone back to the old one, though it doesn't answer there either. Take a look at its screen (%w)", m.Name, m.Address, err)
}

// onTrial connects to a machine that tries config.
func onTrial(ctx context.Context, machines Machines, m render.Machine, config []byte, timeout time.Duration) (Node, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	node, _, err := Reach(ctx, machines, m)
	if err != nil {
		return nil, err
	}

	differs, err := node.DryRun(ctx, config)
	if err == nil && differs {
		err = errors.New("it answers, but with another config")
	}

	if err != nil {
		node.Close()

		return nil, err
	}

	return node, nil
}
