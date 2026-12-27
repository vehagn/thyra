package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
)

// theNetworks are answers that use most of what there is: VMs on lan too, the machines on ceph,
// a VLAN for VMs, a shared address for the Kubernetes API, and another service subnet.
var theNetworks = []string{
	"y",
	"", "10.10.10.0/24",
	"30", "iot", "", "", "",
	"",
	"192.0.2.9",
	"", "10.43.0.0/16",
}

// networksOf are the links that a machine's config sets up.
func networksOf(t *testing.T, m *bootedMachine) []string {
	t.Helper()

	cfg, err := configloader.NewFromBytes(m.config)
	if err != nil {
		t.Fatal(err)
	}

	var links []string

	for _, d := range cfg.NetworkCommonLinkConfigs() {
		s := []string{d.Name()}

		switch d := d.(type) {
		case talosconfig.NetworkBridgeConfig:
			s = append(s, "bridge of "+strings.Join(d.Links(), ", "))

			if mac, ok := d.HardwareAddress().Get(); ok {
				s = append(s, "with its MAC "+macString(mac))
			}
		case talosconfig.NetworkVLANConfig:
			s = append(s, fmt.Sprintf("VLAN %d on %s", d.VLANID(), d.ParentLink()))
		}

		for _, a := range d.Addresses() {
			s = append(s, a.Address().String())
		}

		links = append(links, strings.Join(s, ", "))
	}

	for _, d := range cfg.NetworkDHCPv4Configs() {
		links = append(links, "DHCP on "+d.Name())
	}

	slices.Sort(links)

	return links
}

func wantNetworks(t *testing.T, m *bootedMachine, want ...string) {
	t.Helper()

	if got := networksOf(t, m); !slices.Equal(got, want) {
		t.Errorf("the machine at %s has the networks\n\t%s\nwant\n\t%s", m.address, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
	}
}

// thyra init --advanced leaves the networks to bootstrap, which asks about them on the first
// machine, and then each machine for its own address. Everything comes out as plain documents,
// and Cilium gets what it needs for them.
func TestNetworks(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 2)

	if _, err := scaffold.Write(l.dir, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: "machineconfig"}, cilium.New().Part()); err != nil {
		t.Fatal(err)
	}

	w := newTestWorkspace(t, l.dir, "main")

	if err := askForLater(&ui.Prompter{In: bufio.NewReader(strings.NewReader("y\nn\n")), Out: io.Discard, TTY: true}, w, &bootstrapOptions{advanced: true}); err != nil || settled(w, networksFile) {
		t.Fatalf("settled: %v, %v", settled(w, networksFile), err)
	}

	answers := slices.Concat([]string{commitCluster, theKingston, fromTheList, nameLAN, nameCeph}, theNetworks,
		[]string{"10.10.10.300", "10.10.10.11", ""}, []string{noExtension, noWatchdog, wipe, commitMachines})

	b, err := l.run([]string{"node-1", "node-2"}, answers...)
	if err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()

	const mac = "with its MAC 00:1e:06:45:e1:44"

	wantNetworks(t, l.machines[0], "DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, "+mac, "ceph, 10.10.10.11/24", "iot, VLAN 30 on lan")
	wantNetworks(t, l.machines[1], "DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, "+mac, "ceph, 10.10.10.102/24", "iot, VLAN 30 on lan")

	for text, on := range map[string][2]bool{
		"podSubnets:\n    - 10.244.0.0/16":         {true, true},
		"serviceSubnets:\n    - 10.43.0.0/16":      {true, true},
		"validSubnets:\n        - 192.0.2.0/24":    {true, true},
		"advertisedSubnets:\n    - 192.0.2.0/24":   {true, false},
		"kind: Layer2VIPConfig\nname: 192.0.2.9\n": {true, false},
	} {
		for i, m := range l.machines {
			if strings.Contains(string(m.config), text) != on[i] {
				t.Errorf("node-%d has %q: %v, want %v", i+1, text, !on[i], on[i])
			}
		}
	}

	if got := b.inv.Cluster.Endpoint; got != "https://192.0.2.9:6443" {
		t.Errorf("the endpoint is %s", got)
	}

	want := map[string]any{"bpf": map[string]any{"vlanBypass": []any{0}}, "cni": map[string]any{"exclusive": false},
		"socketLB": map[string]any{"hostNamespaceOnly": true}, "devices": "br-lan"}

	values := ciliumValues(t, l.dir)
	for k, v := range want {
		if fmt.Sprint(values[k]) != fmt.Sprint(v) {
			t.Errorf("Cilium's %s is %v, want %v", k, values[k], v)
		}
	}

	if fmt.Sprint(values["ipam"]) != "map[mode:kubernetes]" {
		t.Errorf("Cilium's ipam is %v", values["ipam"])
	}

	// Again: nothing to ask.
	b = l.bootstrapper("thyra bootstrap")
	b.o.advanced = true

	if err := l.steps(b, []string{"node-1", "node-2"}); err != nil {
		t.Fatal(err)
	}

	// A machine that is added is asked for its own address alone.
	if err := b.record(context.Background(), nil); err != nil {
		t.Fatal(err)
	}

	l.switchOn(l.machine("node-3", testUUID, "192.0.2.103"))

	if err := l.add([]string{"node-3"}, "", likeTheOthers, "10.10.10.102", "10.10.10.13", noExtension, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	wantNetworks(t, l.machines[2], "DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, "+mac, "ceph, 10.10.10.13/24", "iot, VLAN 30 on lan")

	// An address made static takes the place of DHCP, on the bridge.
	s := staticNet{alias: "br-lan", kind: netconfig.BridgeKind, mac: "00:1e:06:45:e1:44", address: mustPrefix("192.0.2.101/24"),
		gateway: mustAddr("192.0.2.1"), dns: []netip.Addr{mustAddr("192.0.2.1")}, noDHCP: true}
	if err := setMachineStatic(filepath.Join(l.dir, "machineconfig/machines/node-1.yaml"), "node-1", s); err != nil {
		t.Fatal(err)
	}

	r, cluster, err := b.renderer(l.keys)
	if err != nil {
		t.Fatal(err)
	}

	res, err := r.Machine(cluster, l.machineDoc("node-1"))
	if err != nil {
		t.Fatal(err)
	}

	wantNetworks(t, &bootedMachine{config: res.Config}, "br-iot, bridge of iot", "br-lan, bridge of lan, "+mac+", 192.0.2.101/24", "ceph, 10.10.10.11/24", "iot, VLAN 30 on lan")
}

// ciliumValues are the values that bootstrap/ installs Cilium with.
func ciliumValues(t *testing.T, root string) map[string]any {
	t.Helper()

	f, err := os.Open(filepath.Join(root, "bootstrap/10-cilium.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	for dec := yaml.NewDecoder(f); ; {
		var doc struct {
			Data map[string]string `yaml:"data"`
		}

		if err := dec.Decode(&doc); err != nil {
			t.Fatal(err)
		}

		if v, ok := doc.Data["values.yaml"]; ok {
			values := map[string]any{}
			if err := yaml.Unmarshal([]byte(v), &values); err != nil {
				t.Fatal(err)
			}

			return values
		}
	}
}

// A machine that Thyra doesn't reach on its new networks goes back, and everything about them is
// asked again. What it then tried isn't, by the next run either.
func TestNetworksAreTried(t *testing.T) {
	t.Parallel()

	l := newLab(t, true, 1)

	b := l.bootstrapper("thyra bootstrap --advanced", slices.Concat(
		[]string{commitCluster, theKingston, allForTalos, noVolume, fromTheList, nameLAN, nameCeph},
		[]string{"198.51.100.11/24", "", ""}, []string{"", "nobody", "7", "guests", "", "", "", "", "", ""}, // Thyra can't reach that subnet
		[]string{"192.0.2.11/24", "", ""}, theNetworks, []string{""},
		[]string{noExtension, noWatchdog, "n"})...)
	b.o.advanced = true

	if err := l.steps(b, []string{"node-1"}); err == nil || !strings.Contains(err.Error(), "No disk has been touched") {
		t.Fatalf("err %v", err)
	}

	const goOn, theSame = "y", ""

	if _, err := l.run(nil, goOn, commitCluster, theSame, "", "", noExtension, noWatchdog, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	wantNetworks(t, l.machines[0], "br-iot, bridge of iot", "br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44, 192.0.2.11/24", "ceph, 10.10.10.11/24", "iot, VLAN 30 on lan")
}

// The only machine of a cluster gets partitions and networks by starting over as well: a static
// address that it had moves to the bridge. The run after one that stopped knows what the machine
// has tried, and later ones leave its Machine as it is.
func TestAdvancedStartsOver(t *testing.T) {
	const mac = "with its MAC 00:1e:06:45:e1:44"

	for name, test := range map[string]struct {
		static bool
		want   []string
	}{
		"DHCP":   {false, []string{"DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, " + mac, "ceph, 10.10.10.101/24", "iot, VLAN 30 on lan"}},
		"static": {true, []string{"br-iot, bridge of iot", "br-lan, bridge of lan, " + mac + ", 192.0.2.11/24", "ceph, 10.10.10.11/24", "iot, VLAN 30 on lan"}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newCluster(t, test.static, 1, 1)
			m := l.machines[0]
			wantVolumes(t, m, "META STATE EPHEMERAL", "bluestore")
			l.reset(m)

			b := l.bootstrapper("thyra bootstrap --advanced", slices.Concat([]string{"100GB", "data", onKingston, allOfIt, filesystem, noVolume},
				theNetworks, []string{"", noExtension, noWatchdog, "n"})...)
			b.o.advanced = true

			if err := l.steps(b, nil); err == nil || !strings.Contains(err.Error(), "No disk has been touched") {
				t.Fatalf("err %v", err)
			}

			said := captureUI(t)

			b, err := l.run(nil, "y", commitCluster, noExtension, noWatchdog, wipe, commitMachines)
			if err != nil {
				t.Fatal(err)
			}

			wantText(t, said.String(), "network     enp2s0  10G, MAC 00:1e:06:45:e1:44, bus 0000:02:00.0, driver r8169  (reached Thyra)")

			l.wantInstalled()
			wantVolumes(t, m, "META STATE EPHEMERAL u-data", "bluestore")
			wantNetworks(t, m, test.want...)

			if got := b.inv.Cluster.Endpoint; got != "https://192.0.2.9:6443" {
				t.Errorf("the endpoint is %s", got)
			}

			if test.static {
				wantText(t, string(m.config), "gateway: 192.0.2.1\n", "nameservers:\n    - address: 192.0.2.1\n")
			}

			head := l.git("rev-parse", "HEAD")
			l.reset(m)

			if _, err := l.run(nil, noExtension, noWatchdog, wipe); err != nil {
				t.Fatal(err)
			}

			l.wantInstalled()
			wantVolumes(t, m, "META STATE EPHEMERAL u-data", "bluestore")
			wantNetworks(t, m, test.want...)

			if got := l.git("rev-parse", "HEAD"); got != head {
				t.Errorf("HEAD is %s, was %s:\n%s", got, head, l.git("show", "HEAD"))
			}
		})
	}
}

// Where no other machine says which addresses the machines have on a network, that is asked.
func TestNetworksWithoutMachines(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 1)

	b := l.bootstrapper("thyra bootstrap --advanced", slices.Concat([]string{commitCluster, theKingston, allForTalos, noVolume, fromTheList, nameLAN, nameCeph}, theNetworks,
		[]string{"", noExtension, noWatchdog, wipe, commitMachines})...)
	b.o.advanced = true

	if err := l.steps(b, []string{"node-1"}); err != nil {
		t.Fatal(err)
	}

	l.reset(l.machines[0])
	l.git("rm", "-q", "machineconfig/machines/node-1.yaml")
	l.git("commit", "-qm", "enrol node-1 again")

	const onCeph, onIoT = "10.10.10.0/24", ""

	if _, err := l.run([]string{"node-1"}, onCeph, onIoT, "10.10.10.21", noExtension, noWatchdog, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
	wantNetworks(t, l.machines[0], "DHCP on br-lan", "br-iot, bridge of iot", "br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44", "ceph, 10.10.10.21/24", "iot, VLAN 30 on lan")
}

func TestCheckSubnet(t *testing.T) {
	t.Parallel()

	n := &networks{pods: mustPrefix("10.244.0.0/16"), list: []*clusterNetwork{
		{name: "lan", subnet: mustPrefix("192.168.1.0/24")}, {name: "iot", vlan: 30, vms: true}, {name: "ceph", subnet: mustPrefix("10.10.10.0/24")},
	}}

	for v, ok := range map[string]bool{
		"10.43.0.0/16": true, "10.96.0.0/12": true,
		"10.43.0.0": false, "fd00::/64": false, // no IPv4 subnet
		"10.0.0.0/8": false, "10.43.0.0/25": false, // too large and too small
		"10.244.8.0/24": false, "10.10.0.0/16": false, "192.168.0.0/16": false, // taken
	} {
		if err := n.checkSubnet(v, 12, 24); (err == nil) != ok {
			t.Errorf("%s: %v", v, err)
		}
	}
}

func TestCheckHost(t *testing.T) {
	t.Parallel()

	subnet, taken := mustPrefix("10.10.8.0/22"), map[netip.Addr]string{mustAddr("10.10.10.11"): "node-1"}

	for v, ok := range map[string]bool{
		"10.10.10.12": true, "10.10.9.0": true, "10.10.8.255": true,
		"10.10.10.11": false, "10.10.8.0": false, "10.10.11.255": false, "10.10.12.1": false, "10.10.10.12/22": false,
	} {
		if err := checkHost(v, subnet, taken); (err == nil) != ok {
			t.Errorf("%s: %v", v, err)
		}
	}

	if got := hostIn(subnet, mustAddr("192.168.1.203")); got != mustAddr("10.10.9.203") {
		t.Errorf("the default is %s", got)
	}
}
