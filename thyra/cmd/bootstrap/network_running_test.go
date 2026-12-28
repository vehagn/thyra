package bootstrap

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/netdocs"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/scaffold"
)

// newRunningCluster is a cluster whose machines don't have to stay ready for long after a change.
func newRunningCluster(t *testing.T, static bool, count, controlPlanes int) *lab {
	t.Helper()

	l := newCluster(t, static, count, controlPlanes)
	l.write("machineconfig/rollout.yaml", "apiVersion: thyroros.dev/v1alpha1\nkind: RolloutPolicy\nmetadata:\n  name: rollout\nspec:\n  readyFor: 0s\n")
	l.git("add", ".")
	l.git("commit", "-qm", "be quick")

	return l
}

// askNetworks runs thyra bootstrap --advanced on a cluster that runs, with answers for its
// networks, and returns what it says.
func (l *lab) askNetworks(answers ...string) (string, error) {
	l.t.Helper()

	out := testkit.CaptureUI(l.t)
	b := l.bootstrapper("thyra bootstrap", answers...)
	b.o.Advanced = true

	err := l.steps(b, nil)

	return out.String(), err
}

// sync is thyra sync.
func (l *lab) sync() {
	l.t.Helper()

	if err := l.bootstrapper("thyra sync").syncOnly(context.Background(), nil); err != nil {
		l.t.Fatal(err)
	}
}

func (l *lab) read(file string) string {
	l.t.Helper()

	data, err := os.ReadFile(filepath.Join(l.dir, file))
	if err != nil {
		l.t.Fatal(err)
	}

	return string(data)
}

func wantText(t *testing.T, text string, want ...string) {
	t.Helper()

	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in\n%s", w, text)
		}
	}
}

// On a cluster that runs, thyra bootstrap --advanced asks about the networks too. It changes
// nothing on the machines, and says what is left to do: Cilium's values, thyra sync, and then
// the shared address as the endpoint.
func TestNetworksOfARunningCluster(t *testing.T) {
	l := newRunningCluster(t, false, 2, 1)

	if _, err := scaffold.Write(l.dir, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: "machineconfig"}, cilium.New().Part()); err != nil {
		t.Fatal(err)
	}

	l.edit("machineconfig/machines/node-1.yaml", "spec:\n", "spec:\n  # The one with the blue cable.\n")
	l.git("add", ".")
	l.git("commit", "-qm", "Cilium")
	l.sync()

	said, err := l.askNetworks("", "y", // VMs on lan too
		"", "10.244.8.0/24", "10.96.4.0/22", "10.10.10.0/24", // the pods and the services have the first two
		"30", "iot", "", "", "",
		"192.0.2.102", "192.0.2.9", // node-2 has the first
		"", "10.10.10.101", "", // node-1 has it
		commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	wantText(t, said, "10.244.8.0/24 overlaps with the pods' subnet, 10.244.0.0/16", "10.96.4.0/22 overlaps with the services' subnet, 10.96.0.0/12",
		"node-2 already has 192.0.2.102", "node-1 already has 10.10.10.101", "devices: br-lan", "forceDeviceDetection: true",
		"Set endpoint: https://192.0.2.9:6443 in machineconfig/cluster.yaml")
	wantText(t, l.git("log", "-1", "--format=%s"), "feat(home): add networks")
	wantText(t, l.read("machineconfig/machines/node-1.yaml"), "  # The one with the blue cable.\n", "10.10.10.101/24")
	wantText(t, l.read("bootstrap/10-cilium.yaml"), "    devices: br-lan ")

	if s := l.git("status", "--porcelain"); s != "" {
		t.Errorf("not committed:\n%s", s)
	}

	for _, file := range []string{"machineconfig/cluster.yaml", "machineconfig/common/networks.yaml"} {
		if s := l.read(file); strings.Contains(s, "192.0.2.9:") || strings.Contains(s, "podSubnets") {
			t.Errorf("%s says\n%s", file, s)
		}
	}

	for _, m := range l.machines {
		wantNetworks(t, m)
	}

	l.sync()

	for i, m := range l.machines {
		wantNetworks(t, m, "DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44",
			"ceph, 10.10.10."+[]string{"101", "102"}[i]+"/24", "iot, VLAN 30 on lan")

		if vip := strings.Contains(string(m.config), "kind: Layer2VIPConfig\nname: 192.0.2.9\nlink: br-lan\n"); vip != (i == 0) {
			t.Errorf("node-%d has the shared address: %v", i+1, vip)
		}
	}

	l.edit("machineconfig/cluster.yaml", "endpoint: https://192.0.2.101:6443", "endpoint: https://192.0.2.9:6443")
	l.git("commit", "-qam", "the shared address")
	l.sync()
	l.wantPlan(map[string]string{"node-1": "none", "node-2": "none"})
	wantText(t, string(l.machines[0].config), "endpoint: https://192.0.2.9:6443\n", "issuerURL: https://192.0.2.101:6443\n") // which the pods' tokens are from

	// Again: nothing to ask, and a new machine only for its own address.
	if _, err := l.askNetworks(); err != nil {
		t.Fatal(err)
	}

	l.switchOn(l.machine("node-3", uuid3, "192.0.2.103"))

	if err := l.add([]string{"node-3"}, "", likeTheOthers, "", noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	wantNetworks(t, l.machines[2], "DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44", "ceph, 10.10.10.103/24", "iot, VLAN 30 on lan")
}

// A static address moves to the bridge that VMs join lan by, or stays exactly as it is.
func TestStaticAddressesOfARunningCluster(t *testing.T) {
	for _, test := range []struct {
		name    string
		answers []string
		want    []string
		removed string // lines from node-1's file
	}{
		{"with VMs on lan", []string{"", "y", "nobody", "", "", commitMachines},
			[]string{"br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44, 192.0.2.11/24"}, "7"},
		{"without", []string{"", "", "", "10.10.10.0/24", "", "", "", "", commitMachines},
			[]string{"ceph, 10.10.10.11/24", "lan, 192.0.2.11/24"}, "0"},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := newRunningCluster(t, true, 2, 2)

			if _, err := l.askNetworks(test.answers...); err != nil {
				t.Fatal(err)
			}

			if s := strings.Fields(l.git("show", "--numstat", "--format=", "HEAD", "--", "machineconfig/machines/node-1.yaml")); s[1] != test.removed {
				t.Errorf("%s lines are gone from node-1's file, want %s:\n%s", s[1], test.removed, l.git("show", "HEAD", "--", "machineconfig/machines/node-1.yaml"))
			}

			l.sync()
			wantNetworks(t, l.machines[0], test.want...)
			wantText(t, string(l.machines[0].config), "gateway: 192.0.2.1", "nameservers:\n    - address: 192.0.2.1")
		})
	}
}

// Where only some machines have a static address, the others go on with DHCP, and these without.
func TestStaticAddressAmongOthers(t *testing.T) {
	l := newRunningCluster(t, false, 2, 1)

	s := netdocs.Static{Alias: "lan", MAC: "00:1e:06:45:e1:44", Address: netip.MustParsePrefix("192.0.2.102/24"), Gateway: netip.MustParseAddr("192.0.2.1")}
	if err := netdocs.SetStatic(filepath.Join(l.dir, "machineconfig/machines/node-2.yaml"), "node-2", s); err != nil {
		t.Fatal(err)
	}

	l.git("commit", "-qam", "node-2 keeps its address")
	l.sync()

	if _, err := l.askNetworks("", "", "", "10.10.10.0/24", "", "", "", "", commitMachines); err != nil {
		t.Fatal(err)
	}

	l.sync()
	wantNetworks(t, l.machines[0], "DHCP on lan", "ceph, 10.10.10.101/24")
	wantNetworks(t, l.machines[1], "ceph, 10.10.10.102/24", "lan, 192.0.2.102/24")
}

// DHCP moves to the bridge as well. A machine with an address on another port has a document of
// its own for it, which would have Talos go on asking for an address on lan.
func TestOwnDHCPOfARunningCluster(t *testing.T) {
	l := newRunningCluster(t, false, 2, 1)
	l.edit("machineconfig/machines/node-2.yaml", "spec:\n", `spec:
  patches:
    - {apiVersion: v1alpha1, kind: LinkConfig, name: ceph, addresses: [{address: 10.10.10.33/24}]}
    - {apiVersion: v1alpha1, kind: DHCPv4Config, name: lan}
`)
	l.git("commit", "-qam", "an address on ceph")
	l.sync()

	if _, err := l.askNetworks("", "y", "", "10.10.10.0/24", "", "", "", commitMachines); err != nil {
		t.Fatal(err)
	}

	l.sync()
	wantNetworks(t, l.machines[0], "DHCP on br-lan", "br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44", "ceph, 10.10.10.101/24")
	wantNetworks(t, l.machines[1], "DHCP on br-lan", "br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44", "ceph, 10.10.10.33/24")
}

// A machine's own documents for its network only change where those in common/ need it.
func TestMoveLan(t *testing.T) {
	t.Parallel()

	const (
		bridge = "{kind: BridgeConfig, name: br-lan, links: [lan]}"
		dhcp   = "{kind: DHCPv4Config, name: lan}"
		noDHCP = "{kind: DHCPv4Config, name: lan, $patch: delete}"
		vlan   = "{kind: VLANConfig, name: mgmt, vlanID: 10, parent: lan}"
		dns    = "{kind: ResolverConfig, nameservers: [{address: 192.0.2.1}]}"
	)

	on := func(kind, link string) string {
		return "{kind: " + kind + ", name: " + link + ", addresses: [{address: 192.0.2.11/24}], routes: [{gateway: 192.0.2.1}]}"
	}

	for name, test := range map[string]struct {
		common, main string
		own          []string
		keeps        []string // of its documents, or nil: all of them, and nothing moves
		static       bool     // its address is written anew
		err          string
	}{
		"an address to the bridge":        {common: bridge, main: "br-lan", own: []string{on("LinkConfig", "lan"), dns}, keeps: []string{"ResolverConfig"}, static: true},
		"one by the kernel's name":        {common: bridge, main: "br-lan", own: []string{on("LinkConfig", "enp2s0")}, keeps: []string{}, static: true},
		"one with an MTU":                 {common: bridge, main: "br-lan", own: []string{strings.Replace(on("LinkConfig", "lan"), ", ", ", mtu: 9000, ", 1)}, err: "more in it"},
		"one that is there":               {common: bridge, main: "br-lan", own: []string{on("BridgeConfig", "br-lan"), dns}},
		"without a bridge":                {main: "lan", own: []string{on("LinkConfig", "enp2s0"), dns}},
		"where the others have DHCP":      {common: dhcp, main: "lan", own: []string{dns, on("LinkConfig", "lan")}, keeps: []string{"ResolverConfig"}, static: true},
		"where they do, and it opted out": {common: dhcp, main: "lan", own: []string{on("LinkConfig", "lan"), noDHCP}},
		"DHCP to the bridge":              {common: bridge, main: "br-lan", own: []string{dhcp, dns}, keeps: []string{"ResolverConfig"}},
		"DHCP beside a VLAN":              {common: vlan, main: "mgmt", own: []string{dhcp, on("VLANConfig", "mgmt")}},
	} {
		t.Run(name, func(t *testing.T) {
			docs, err := netdocs.DecodeLinks([]byte(test.common))
			if err != nil {
				t.Fatal(err)
			}

			own := make([]yaml.Node, len(test.own))
			for i, p := range test.own {
				if err := yaml.Unmarshal([]byte(p), &own[i]); err != nil {
					t.Fatal(err)
				}

				own[i] = *own[i].Content[0]
			}

			w := &waitingMachine{doc: v1alpha1.NewMachine("node-1", v1alpha1.MachineSpec{Address: "192.0.2.11", Patches: own}), hw: &machineHardware{}}

			err = w.moveLan(docs, test.main)
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("err %v", err)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			want := test.keeps
			if want == nil {
				want = netdocs.PatchNames(own)
			}

			if got := netdocs.PatchNames(w.patches()); !slices.Equal(got, want) {
				t.Errorf("it keeps %q, want %q", got, want)
			}

			if s := w.hw.static; (s != nil) != test.static || s != nil && (s.LinkName() != test.main || s.Address.String() != "192.0.2.11/24" || s.Gateway.String() != "192.0.2.1" || s.DNS != nil) {
				t.Errorf("its static address is %+v", s)
			}
		})
	}
}

// An address that the control planes share already isn't asked for, and has to move with lan.
func TestSharedAddressOfARunningCluster(t *testing.T) {
	l := newRunningCluster(t, false, 1, 1)
	l.write("machineconfig/controlplane/ours.yaml", "apiVersion: v1alpha1\nkind: Layer2VIPConfig\nname: 192.0.2.9\nlink: lan\n")
	l.git("add", ".")
	l.git("commit", "-qm", "share an address")

	said, err := l.askNetworks("", "y", "nobody", "", commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	wantText(t, said, "The control planes share 192.0.2.9 on lan. Make sure to change the link of that Layer2VIPConfig to br-lan before you commit", "Restart Flannel")
}

// What stops it, before anything is written.
func TestNetworksOfARunningClusterRefused(t *testing.T) {
	for _, test := range []struct {
		name    string
		static  bool
		answers []string
		before  func(l *lab)
		want    string
	}{
		{"a machine is off", false, []string{"", ""}, func(l *lab) { l.machines[1].off = true }, "We need every machine to answer"},
		{"another machine has its address", false, []string{""}, func(l *lab) {
			l.machines[0].address, l.machines[1].address = l.machines[1].address, l.machines[0].address
		}, rollout.ErrOtherMachine.Error()},
		{"its document for lan has an MTU too", true, []string{"", "y", "nobody", "", ""}, func(l *lab) {
			l.edit("machineconfig/machines/node-1.yaml", "      addresses:\n        - address: 192.0.2.11/24\n", "      mtu: 9000\n      addresses:\n        - address: 192.0.2.11/24\n")
			l.git("commit", "-qam", "jumbo frames")
		}, "with more in it than we know how to move"},
		{"no", false, []string{"n"}, func(*lab) {}, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			l := newRunningCluster(t, test.static, 2, 1)
			test.before(l)

			_, err := l.askNetworks(test.answers...)
			if test.want == "" && err != nil || test.want != "" && (err == nil || !strings.Contains(err.Error(), test.want)) {
				t.Errorf("err %v, want %q", err, test.want)
			}

			if s := l.git("status", "--porcelain"); s != "" {
				t.Errorf("changed:\n%s", s)
			}
		})
	}
}
