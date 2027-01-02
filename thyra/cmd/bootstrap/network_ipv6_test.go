package bootstrap

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/modules/cilium"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/scaffold"
)

const (
	useIPv6      = "y"
	nobodyOnCeph = "nobody"
	noVLAN       = ""
	ownAddress   = "" // the Kubernetes API has node-1's
)

// Each machine gets an IPv6 address beside its IPv4 one, which stays first, and Kubernetes only
// looks for the ones that we wrote. Machines that join later, or in the place of another, get one as well.
func TestIPv6(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		static   bool
		answers  []string // about the networks, up to IPv6
		main     []string
		networks func(address string) []string
	}{
		"static": {true, []string{"", nobodyOnCeph, noVLAN, ownAddress, "", ""}, []string{"192.0.2.11", "192.0.2.12", "192.0.2.13"},
			func(a string) []string { return []string{"lan, " + six(a) + ", " + a + "/24"} }},
		"DHCP": {false, []string{"", nobodyOnCeph, noVLAN, ownAddress, "", ""}, []string{"192.0.2.101", "192.0.2.102", "192.0.2.103"},
			func(a string) []string { return []string{"DHCP on lan", "lan, " + six(a)} }},
		"a bridge": {true, []string{"y", nobodyOnCeph, noVLAN, ownAddress, "", ""}, []string{"192.0.2.11", "192.0.2.12", "192.0.2.13"},
			func(a string) []string {
				return []string{"br-lan, bridge of lan, with its MAC 00:1e:06:45:e1:44, " + six(a) + ", " + a + "/24"}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			l := newLab(t, test.static, 2)

			if _, err := scaffold.Write(l.dir, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: "machineconfig"}, cilium.New().Part()); err != nil {
				t.Fatal(err)
			}

			address := func(i int) (answers []string) {
				if test.static {
					answers = []string{test.main[i] + "/24", "", ""}
				}

				return answers
			}

			b := l.bootstrapper("thyra bootstrap --advanced", slices.Concat([]string{commitCluster, theKingston, allForTalos, noVolume, fromTheList, nameLAN, nameCeph},
				address(0), test.answers,
				[]string{useIPv6, "192.0.2.0/24", "fe80::/64", "fd12:3456:789a::/48", "fd12:3456:789a:110::/64", "fd12:3456:789a:110::1"},
				[]string{"fd12:3456:789a:110::/56", "", "fd12:3456:789a:f000::/112", ""},
				[]string{"192.0.2.11", "fd12:3456:789a:110::1", "fd12:3456:789a:110:21e:6ff:fe45:e144", ""},
				address(1), []string{""},
				[]string{noExtension, noWatchdog, wipe, commitMachines})...)
			b.o.Advanced = true

			if err := l.steps(b, []string{"node-1", "node-2"}); err != nil {
				t.Fatal(err)
			}

			l.wantInstalled()

			for i, m := range l.machines {
				wantNetworks(t, m, test.networks(test.main[i])...)
				wantText(t, string(m.config), "podSubnets:\n    - 10.244.0.0/16\n    - fd12:3456:789a:f000::/56\n",
					"serviceSubnets:\n    - 10.96.0.0/12\n    - fd12:3456:789a:ff00::/112\n",
					"validSubnets:\n        - 192.0.2.0/24\n        - fd12:3456:789a:110::/96\n", "gateway: fd12:3456:789a:110::1\n")
			}

			wantText(t, string(l.machines[0].config), "advertisedSubnets:\n    - 192.0.2.0/24\n")

			if values := testkit.CiliumValues(t, l.dir); fmt.Sprint(values["ipv6"]) != "map[enabled:true]" {
				t.Errorf("Cilium's ipv6 is %v", values["ipv6"])
			}

			if err := b.record(t.Context(), nil); err != nil {
				t.Fatal(err)
			}

			l.switchOn(l.machine("node-3", uuid3, "192.0.2.103"))

			if err := l.add([]string{"node-3"}, slices.Concat([]string{"", likeTheOthers}, address(2), []string{strings.TrimSuffix(six(test.main[0]), "/64"), ""},
				[]string{noExtension, wipe, commitMachines})...); err != nil {
				t.Fatal(err)
			}

			wantNetworks(t, l.machines[2], test.networks(test.main[2])...)
		})
	}
}

// The values also find Cilium's file in a repository that has Thyra's folders somewhere else.
func TestValuesInAnotherFolder(t *testing.T) {
	t.Parallel()

	w := testkit.NewWorkspace(t, t.TempDir(), "main")
	w.Context.Spec.Repository.Path = "thyra/machineconfig"

	if _, err := scaffold.Write(w.Root, scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: w.Path()}, cilium.New().Part()); err != nil {
		t.Fatal(err)
	}

	n := &networks{list: []*clusterNetwork{{name: "lan"}}, v6: &ipv6{}}
	if err := n.setValues(&bootstrapper{w: w}); err != nil {
		t.Fatal(err)
	}

	if values := testkit.CiliumValues(t, filepath.Join(w.Root, "thyra")); fmt.Sprint(values["ipv6"]) != "map[enabled:true]" {
		t.Errorf("Cilium's ipv6 is %v", values["ipv6"])
	}
}

// A cluster with Flux has the values twice, since Flux would undo those that only the install has.
func TestValuesForFlux(t *testing.T) {
	t.Parallel()

	w := testkit.NewWorkspace(t, t.TempDir(), "main")

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: w.Path(), FluxPath: "clusters/home"}
	if _, err := scaffold.Write(w.Root, v, cilium.New().Part(), flux.New().Part()); err != nil {
		t.Fatal(err)
	}

	const release = "infrastructure/network/cilium/helm-release.yaml"

	n := &networks{list: []*clusterNetwork{{name: "lan"}}, v6: &ipv6{}, running: true}
	for range 2 { // the second time it has them already
		if err := n.setValues(&bootstrapper{w: w}); err != nil {
			t.Fatal(err)
		}
	}

	data, err := os.ReadFile(filepath.Join(w.Root, release))
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		Spec struct{ Values map[string]any }
	}

	docs := strings.Split(string(data), "\n---\n")
	if err := yaml.Unmarshal([]byte(docs[len(docs)-1]), &got); err != nil {
		t.Fatal(err)
	}

	if want := testkit.CiliumValues(t, w.Root); fmt.Sprint(want["ipv6"]) != "map[enabled:true]" || !reflect.DeepEqual(got.Spec.Values, want) {
		t.Errorf("Flux gives Cilium %v, and it was installed with %v", got.Spec.Values, want)
	}

	if !slices.Equal(n.released, []string{"Cilium"}) {
		t.Errorf("Flux gives the values to %v", n.released)
	}
}

// six is the IPv6 address that goes with an IPv4 one.
func six(address string) string {
	return "fd12:3456:789a:110::" + address[strings.LastIndex(address, ".")+1:] + "/64"
}

// Flannel has to be told which port to use, since it looks for an IPv6 gateway otherwise.
func TestIPv6WithFlannel(t *testing.T) {
	t.Parallel()

	l := newLab(t, false, 1)

	b := l.bootstrapper("thyra bootstrap --advanced", commitCluster, theKingston, allForTalos, noVolume, fromTheList, nameLAN, nameCeph,
		"", "machines", "10.10.10.0/24", noVLAN, "ceph", ownAddress, "", "",
		useIPv6, "fd12:3456:789a:110::/64", "", "", "",
		"", "", // node-1's addresses on ceph
		noExtension, noWatchdog, wipe, commitMachines)
	b.o.Advanced = true

	if err := l.steps(b, []string{"node-1"}); err != nil {
		t.Fatal(err)
	}

	wantNetworks(t, l.machines[0], "DHCP on lan", "ceph, 10.10.10.101/24, fd12:3456:789a:110::101/64")
	wantText(t, string(l.machines[0].config), "extraArgs:\n    - --iface-can-reach=10.10.10.254\n", "backendType: vxlan\n")
	wantText(t, l.git("ls-files"), filepath.Join("machineconfig", "controlplane", "flannel.yaml"))

	// Without a machine that has such an address, the config still says where they are.
	l.reset(l.machines[0])
	l.git("rm", "-q", "machineconfig/machines/node-1.yaml")
	l.git("commit", "-qm", "enrol node-1 again")

	if _, err := l.run([]string{"node-1"}, "10.10.10.0/24", "10.10.10.21", "fd12:3456:789a:110::21", noExtension, noWatchdog, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	wantNetworks(t, l.machines[0], "DHCP on lan", "ceph, 10.10.10.21/24, fd12:3456:789a:110::21/64")
}

func TestRandomSite(t *testing.T) {
	t.Parallel()

	a, b := randomSite(), randomSite()
	if a == b || a.Bits() != 48 || a != a.Masked() || !strings.HasPrefix(a.String(), "fd") {
		t.Errorf("%s and %s", a, b)
	}
}

func TestHostIn6(t *testing.T) {
	t.Parallel()

	subnet := netip.MustParsePrefix("fd12:3456:789a:110::/96")

	for address, want := range map[string]string{"192.0.2.11/24": "fd12:3456:789a:110::11", "10.10.8.11/22": "fd12:3456:789a:110::8:11"} {
		if got, err := hostIn6(subnet, netip.MustParsePrefix(address)); err != nil || got.String() != want {
			t.Errorf("%s: %s, %v, want %s", address, got, err, want)
		}
	}
}
