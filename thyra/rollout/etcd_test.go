package rollout

import (
	"testing"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

// A member goes by its name. One that never started has none, and goes by its address: that
// alone isn't enough for the others, since a machine may have got the address of an earlier one.
func TestIsMember(t *testing.T) {
	for _, c := range []struct {
		name string
		m    *machineapi.EtcdMember
		want bool
	}{
		{"its name", &machineapi.EtcdMember{Hostname: "node-3", PeerUrls: []string{"https://192.0.2.99:2380"}}, true},
		{"its address, another name", &machineapi.EtcdMember{Hostname: "node-4", PeerUrls: []string{"https://192.0.2.13:2380"}}, false},
		{"its address, never started", &machineapi.EtcdMember{PeerUrls: []string{"https://10.0.0.1:2380", "https://192.0.2.13:2380"}}, true},
		{"another, never started", &machineapi.EtcdMember{PeerUrls: []string{"https://192.0.2.130:2380"}}, false},
	} {
		if got := isMember(c.m, "node-3", "192.0.2.13"); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
