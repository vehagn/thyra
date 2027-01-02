package gates

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/client"
	etcdres "github.com/siderolabs/talos/pkg/machinery/resources/etcd"
	"google.golang.org/grpc/codes"
)

func checkEtcd(ctx context.Context, c *Checker, _ Gate) (string, error) {
	switch {
	case len(c.ControlPlaneNodes) == 0:
		return "", errors.New("there's no control plane node with an address yet")
	case c.Talos == nil:
		return "", errors.New("we can't ask the machines, since the cluster's keys aren't here")
	}

	statuses, errs := make([]*machineapi.EtcdMemberStatus, len(c.ControlPlaneNodes)), make([]error, len(c.ControlPlaneNodes))

	var (
		members []*machineapi.EtcdMember // the longest list that any of them has
		mu      sync.Mutex
		wg      sync.WaitGroup
	)

	for i, address := range c.ControlPlaneNodes {
		wg.Go(func() {
			if statuses[i], errs[i] = c.member(ctx, address); errs[i] != nil {
				return
			}

			list, err := c.members(ctx, address)
			errs[i] = err

			mu.Lock()
			defer mu.Unlock()

			if len(list) > len(members) {
				members = list
			}
		})
	}

	wg.Wait()

	name := func(i int) string {
		for _, m := range members {
			if statuses[i] != nil && m.GetId() == statuses[i].GetMemberId() {
				return m.GetHostname()
			}
		}

		return c.ControlPlaneNodes[i]
	}

	var bad []string

	for i, s := range statuses {
		switch {
		case errs[i] != nil:
			bad = append(bad, fmt.Sprintf("%s: %v", name(i), errs[i]))
		case len(s.GetErrors()) > 0:
			bad = append(bad, name(i)+": "+strings.Join(s.GetErrors(), "; "))
		case s.GetIsLearner():
			bad = append(bad, name(i)+": it's still catching up, and doesn't have a vote yet")
		}
	}

	healthy := len(c.ControlPlaneNodes) - len(bad)
	if len(bad) > 0 {
		return "", fmt.Errorf("%d of %d members are healthy: %s", healthy, len(c.ControlPlaneNodes), strings.Join(bad, ", "))
	}

	// A member that nobody has asked counts towards the majority as well, even if it's long gone.
	if c.All && len(members) > len(c.ControlPlaneNodes) {
		var others []string

		for _, m := range members {
			if !slices.ContainsFunc(statuses, func(s *machineapi.EtcdMemberStatus) bool { return s.GetMemberId() == m.GetId() }) {
				others = append(others, fmt.Sprintf("%s (%s)", m.GetHostname(), etcdres.FormatMemberID(m.GetId())))
			}
		}

		return "", fmt.Errorf("etcd has %d members, but there are only %d control plane nodes in git, so %s shouldn't be there. If it's gone for good, take it out with talosctl etcd remove-member <ID>",
			len(members), len(c.ControlPlaneNodes), strings.Join(others, ", "))
	}

	detail := fmt.Sprintf("%d of %d members are healthy", healthy, len(c.ControlPlaneNodes))
	if healthy < 3 {
		detail += ", so etcd stops while one of them restarts"
	}

	return detail, nil
}

// member is what the etcd of one control plane node says of itself.
func (c *Checker) member(ctx context.Context, address string) (*machineapi.EtcdMemberStatus, error) {
	resp, err := c.Talos.EtcdStatus(client.WithNode(ctx, address))

	switch {
	case client.StatusCode(err) == codes.DeadlineExceeded: // Talos answers once its etcd has joined
		return nil, errors.New("it didn't answer in time")
	case err != nil:
		return nil, err
	case len(resp.GetMessages()) != 1:
		return nil, errors.New("it has no answer")
	}

	return resp.GetMessages()[0].GetMemberStatus(), nil
}

// members are those of the whole etcd, as one control plane node knows them.
func (c *Checker) members(ctx context.Context, address string) ([]*machineapi.EtcdMember, error) {
	resp, err := c.Talos.EtcdMemberList(client.WithNode(ctx, address), &machineapi.EtcdMemberListRequest{})
	if err != nil {
		return nil, err
	}

	var out []*machineapi.EtcdMember
	for _, m := range resp.GetMessages() {
		out = append(out, m.GetMembers()...)
	}

	return out, nil
}
