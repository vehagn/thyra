package netdocs

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/nethelpers"
	"github.com/siderolabs/talos/pkg/machinery/resources/network"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
)

// ReadLease finds the link that holds the address Thyra saw, and that link's gateway
// and DNS: not the other NIC's.
func TestReadLease(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())

	mk := func(t *testing.T, err error) {
		t.Helper()

		if err != nil {
			t.Fatal(err)
		}
	}

	for _, a := range []struct {
		link string
		addr string
	}{{"enp1s0", "192.168.1.67/24"}, {"enp2s0", "192.168.1.203/24"}, {"lo", "127.0.0.1/8"}} {
		r := network.NewAddressStatus(network.NamespaceName, a.link+"/"+a.addr)
		r.TypedSpec().Address = netip.MustParsePrefix(a.addr)
		r.TypedSpec().LinkName = a.link
		mk(t, st.Create(ctx, r))
	}

	for link, mac := range map[string]string{"enp1s0": "00:1e:06:00:00:01", "enp2s0": "00:1e:06:00:00:02"} {
		r := network.NewLinkStatus(network.NamespaceName, link)
		hw, _ := net.ParseMAC(mac)
		r.TypedSpec().PermanentAddr = nethelpers.HardwareAddr(hw)
		r.TypedSpec().HardwareAddr = nethelpers.HardwareAddr(hw)
		mk(t, st.Create(ctx, r))
	}

	for i, rt := range []struct {
		link, gw string
		prio     uint32
	}{{"enp1s0", "192.168.1.1", 1024}, {"enp2s0", "192.168.1.254", 2048}, {"enp2s0", "192.168.1.1", 1024}} {
		r := network.NewRouteStatus(network.NamespaceName, string(rune('a'+i)))
		r.TypedSpec().Family = nethelpers.FamilyInet4
		r.TypedSpec().Gateway = netip.MustParseAddr(rt.gw)
		r.TypedSpec().OutLinkName = rt.link
		r.TypedSpec().Priority = rt.prio
		mk(t, st.Create(ctx, r))
	}

	res := network.NewResolverStatus(network.NamespaceName, network.ResolverID)
	res.TypedSpec().DNSServers = []netip.Addr{netip.MustParseAddr("192.168.1.1"), netip.MustParseAddr("fd00::1")} //nolint:staticcheck // what ReadLease reads
	mk(t, st.Create(ctx, res))

	l, err := ReadLease(ctx, st, netip.MustParseAddr("192.168.1.203"))
	if err != nil {
		t.Fatal(err)
	}

	if l.Link != "enp2s0" || l.MAC != "00:1e:06:00:00:02" || l.Address.String() != "192.168.1.203/24" ||
		l.Gateway.String() != "192.168.1.1" || len(l.DNS) != 1 || l.DNS[0].String() != "192.168.1.1" {
		t.Errorf("lease = %+v", l)
	}

	if _, err := ReadLease(ctx, st, netip.MustParseAddr("192.168.1.99")); err == nil {
		t.Error("an address no link holds: no error")
	}
}

func TestAskStatic(t *testing.T) {
	t.Parallel()

	l := Lease{Link: "enp2s0", MAC: "00:1e:06:00:00:02", Address: netip.MustParsePrefix("192.168.1.203/24"),
		Gateway: netip.MustParseAddr("192.168.1.1"), DNS: []netip.Addr{netip.MustParseAddr("192.168.1.1")}}

	// Defaults: what DHCP gave it.
	s, err := AskStatic(&ui.Prompter{Yes: true}, "hilbert", l, nil)
	if err != nil || s.Address != l.Address || s.Gateway != l.Gateway || s.MAC != l.MAC || len(s.DNS) != 1 {
		t.Fatalf("defaults: %+v, %v", s, err)
	}

	// A typo is asked again; a new subnet moves the default gateway with it.
	in := "192.168.1.300/24\n10.0.0.11/24\n\n1.1.1.1, 9.9.9.9\n"
	p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(in)), Out: io.Discard, TTY: true}

	s, err = AskStatic(p, "hilbert", l, nil)
	if err != nil {
		t.Fatal(err)
	}

	if s.Address.String() != "10.0.0.11/24" || s.Gateway.String() != "10.0.0.1" || len(s.DNS) != 2 || s.DNS[1].String() != "9.9.9.9" {
		t.Errorf("answers: %+v", s)
	}
}

func TestCheckStatic(t *testing.T) {
	t.Parallel()

	for v, ok := range map[string]bool{
		"192.168.1.20/24": true, "192.168.1.20": false, "192.168.1.0/24": false, "fd00::1/64": false, "10.0.0.1/31": false,
	} {
		if err := checkHostPrefix(v); (err == nil) != ok {
			t.Errorf("checkHostPrefix(%q): %v", v, err)
		}
	}

	a := netip.MustParsePrefix("192.168.1.20/24")
	for v, ok := range map[string]bool{"192.168.1.1": true, "192.168.2.1": false, "192.168.1.20": false, "x": false} {
		if err := checkGateway(v, a); (err == nil) != ok {
			t.Errorf("checkGateway(%q): %v", v, err)
		}
	}
}

// A machine's second static address takes the place of the first alone: its link keeps the name
// it has by MAC, and the other link its address.
func TestStaticAddressAgain(t *testing.T) {
	t.Parallel()

	file := filepath.Join(t.TempDir(), "node-1.yaml")
	doc := `apiVersion: thyroros.dev/v1alpha1
kind: Machine
metadata:
  name: node-1
spec:
  role: controlplane
  uuid: 00000000-0000-0000-0000-000000000001
  address: 192.168.1.203
  patches:
    - {apiVersion: v1alpha1, kind: LinkAliasConfig, name: lan, selector: {match: mac(link.permanent_addr) == "00:1e:06:00:00:02"}}
    - {apiVersion: v1alpha1, kind: LinkConfig, name: ceph, addresses: [{address: 10.0.0.1/24}]}
    - {apiVersion: v1alpha1, kind: LinkConfig, name: lan, addresses: [{address: 192.168.1.203/24}], routes: [{gateway: 192.168.1.1}]}
    - {apiVersion: v1alpha1, kind: ResolverConfig, nameservers: [{address: 192.168.1.1}]}
`

	if err := os.WriteFile(file, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}

	want := Static{Alias: "lan", MAC: "00:1e:06:00:00:02", Address: netip.MustParsePrefix("192.168.1.10/24"),
		Gateway: netip.MustParseAddr("192.168.1.254"), DNS: []netip.Addr{netip.MustParseAddr("9.9.9.9")}}
	if err := SetStatic(file, "node-1", want); err != nil {
		t.Fatal(err)
	}

	m, err := clusterdir.ReadMachine(file)
	if err != nil {
		t.Fatal(err)
	}

	if got := PatchNames(m.Spec.Patches); !slices.Equal(got, []string{"LinkAliasConfig lan", "LinkConfig ceph", "LinkConfig lan", "ResolverConfig"}) {
		t.Errorf("patches: %q", got)
	}

	if got := StaticOf(m); got == nil || got.Address != want.Address || got.Gateway != want.Gateway || !slices.Equal(got.DNS, want.DNS) {
		t.Errorf("static address %+v, want %+v", got, want)
	}
}

// A static address written into a Machine renders as valid Talos config, a second
// time replaces the first, and the rest of the file stays.
func TestStaticMachineRenders(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig", StaticAddresses: true}
	if _, err := scaffold.Write(root, v); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(root, "machineconfig")

	inv, err := render.LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	if !inv.Spec.Network.Static() {
		t.Fatalf("spec.network = %+v", inv.Spec.Network)
	}

	s := Static{MAC: "00:1e:06:00:00:02", Address: netip.MustParsePrefix("192.168.1.203/24"),
		Gateway: netip.MustParseAddr("192.168.1.1"), DNS: []netip.Addr{netip.MustParseAddr("192.168.1.1")}}

	patches, err := StaticPatches("hilbert", s)
	if err != nil {
		t.Fatal(err)
	}

	data, err := yamldoc.Marshal(v1alpha1.NewMachine("hilbert", v1alpha1.MachineSpec{
		Role: v1alpha1.RoleControlPlane, UUID: "00000000-0000-0000-0000-000000000001", Address: "192.168.1.203", Patches: patches,
	}))
	if err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(dir, render.MachinesFolder, "hilbert.yaml")
	if err := os.WriteFile(file, append([]byte("# mine\n"), data...), 0o644); err != nil {
		t.Fatal(err)
	}

	s.Address = netip.MustParsePrefix("192.168.1.10/24")
	if err := SetStatic(file, "hilbert", s); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(file)
	if !strings.HasPrefix(string(got), "# mine\n") || strings.Count(string(got), "kind: LinkConfig") != 1 ||
		!strings.Contains(string(got), "192.168.1.10/24") || strings.Contains(string(got), "192.168.1.203") {
		t.Fatalf("machine file:\n%s", got)
	}

	if err := clusterdir.SetEndpoint(filepath.Join(filepath.Dir(dir), render.ClusterFile), "https://192.168.1.10:6443"); err != nil {
		t.Fatal(err)
	}

	inv, err = render.LoadInventory(dir)
	if err != nil {
		t.Fatal(err)
	}

	m, _ := inv.Machine("hilbert")
	if m.Address != "192.168.1.10" {
		t.Errorf("address = %q", m.Address)
	}

	vars, err := inv.Vars()
	if err != nil {
		t.Fatal(err)
	}

	bundle, err := testkit.Secrets()
	if err != nil {
		t.Fatal(err)
	}

	res, err := (&render.Renderer{Dir: dir, TalosVersion: "v1.15.0", Vars: vars, Secrets: bundle}).Machine(inv.Cluster, m)
	if err != nil {
		t.Fatal(err)
	}

	if err := render.Validate(res.Config); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"kind: LinkAliasConfig", `mac(link.permanent_addr) == "00:1e:06:00:00:02"`, "address: 192.168.1.10/24", "gateway: 192.168.1.1", "kind: ResolverConfig"} {
		if !strings.Contains(string(res.Config), want) {
			t.Errorf("rendered config has no %q", want)
		}
	}
}

// A machine's IPv6 address is in a document of its own, and stays when it gets another IPv4 one.
func TestReplacesLeavesIPv6(t *testing.T) {
	t.Parallel()

	s := Static{Alias: "lan", Address: netip.MustParsePrefix("192.0.2.11/24")}

	for doc, want := range map[string]bool{
		"{kind: LinkConfig, name: lan, addresses: [{address: 192.0.2.10/24}]}":                                      true,
		"{kind: BridgeConfig, name: lan, hardwareAddr: 'aa:bb:cc:dd:ee:ff'}":                                        true,
		"{kind: LinkConfig, name: lan, addresses: [{address: 'fd00::11/64'}]}":                                      false,
		"{kind: BridgeConfig, name: lan, hardwareAddr: 'aa:bb:cc:dd:ee:ff', addresses: [{address: 'fd00::11/64'}]}": false,
		"{kind: LinkConfig, name: ceph, addresses: [{address: 192.0.2.10/24}]}":                                     false,
	} {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(doc), &n); err != nil {
			t.Fatal(err)
		}

		if got := s.Replaces(n.Content[0]); got != want {
			t.Errorf("%s: %v, want %v", doc, got, want)
		}
	}
}

func TestNodeSubnets(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "common"), 0o755); err != nil {
		t.Fatal(err)
	}

	const doc = "kind: KubeNodeConfig\nnodeIP:\n  validSubnets: ['192.0.2.0/24', '!192.0.2.9/32', 'fd00::/96']\n"
	if err := os.WriteFile(filepath.Join(dir, "common", "networks.yaml"), []byte("kind: LinkConfig\nname: lan\n---\n"+doc), 0o600); err != nil {
		t.Fatal(err)
	}

	for more, want := range map[string]string{
		"": "[192.0.2.0/24 fd00::/96]",
		"kind: KubeNodeConfig\nnodeIP:\n  validSubnets: [198.51.100.0/24]\n": "[198.51.100.0/24]",
	} {
		if got, err := NodeSubnets(dir, []byte(more)); err != nil || fmt.Sprint(got) != want {
			t.Errorf("with %q: %v, %v, want %s", more, got, err, want)
		}
	}
}
