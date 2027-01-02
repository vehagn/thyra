package rollout

import (
	"context"
	"net/url"
	"slices"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

// EtcdRemover is a control plane node through which another one is taken out of etcd.
type EtcdRemover interface {
	// RemoveEtcdMember takes the member of the machine with this name and address out of
	// etcd. It reports false when etcd has no such member.
	RemoveEtcdMember(ctx context.Context, name, address string) (bool, error)
}

// RemoveEtcdMember goes by the member's name, which is the machine's, and by its address
// for one that never started: that has no name yet.
func (n *talosNode) RemoveEtcdMember(ctx context.Context, name, address string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	resp, err := n.c.EtcdMemberList(ctx, &machineapi.EtcdMemberListRequest{})
	if err != nil {
		return false, err
	}

	for _, msg := range resp.GetMessages() {
		for _, m := range msg.GetMembers() {
			if isMember(m, name, address) {
				return true, n.c.EtcdRemoveMemberByID(ctx, &machineapi.EtcdRemoveMemberByIDRequest{MemberId: m.GetId()})
			}
		}
	}

	return false, nil
}

func isMember(m *machineapi.EtcdMember, name, address string) bool {
	if m.GetHostname() != "" {
		return m.GetHostname() == name
	}

	return slices.ContainsFunc(m.GetPeerUrls(), func(peer string) bool {
		u, err := url.Parse(peer)

		return err == nil && u.Hostname() == address
	})
}
