package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/hardware"
	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// bootedMachine is a machine that booted from its ISO, with Talos's manners as far as
// bootstrap sees them: it asks Thyra for a config until it gets one, its Talos API opens to
// the keys of the config it has, and it installs once, on the first disk that config picks.
type bootedMachine struct {
	uuid, token string
	address     string
	disks       []hardware.Disk

	config []byte
	wiped  []string
}

// lab is a cluster's repository, a Thyra, and machines that ask it for their configs.
type lab struct {
	*testEnv
	dir      string
	mu       sync.Mutex
	machines []*bootedMachine
	// cut ends a bootstrap where it would hand over the configs, or look at the installs.
	cut string
}

// h5Disks are the disks of an Odroid H5, as Talos names them.
func h5Disks(t *testing.T) []hardware.Disk {
	t.Helper()

	rep, err := hardware.FromTalos(context.Background(), h5(t), "h5")
	if err != nil {
		t.Fatal(err)
	}

	return rep.Disks
}

// newLab is a new cluster, and count machines that have booted: node-1 at 192.0.2.101 and
// so on.
func newLab(t *testing.T, static bool, count int) *lab {
	t.Helper()
	isolateGit(t)

	// The machines ask from here, each saying what its address is.
	from := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = net.JoinHostPort(r.Header.Get("From"), "1024")
			h.ServeHTTP(w, r)
		})
	}

	l := &lab{testEnv: newTestEnv(t, from), dir: t.TempDir()}

	v := scaffold.Values{Name: "home", TalosVersion: "v1.15.0", KubernetesVersion: "v1.35.2", Arch: "amd64",
		EnrolmentURL: "https://192.0.2.5:8443", TalosPath: "machineconfig", StaticAddresses: static}
	if _, err := scaffold.Write(l.dir, v); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(l.dir, ".gitignore"), []byte("/.thyra/\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	l.git("init", "-q", "-b", "main")
	l.git("config", "user.name", "Dev")
	l.git("config", "user.email", "dev@example.com")

	w := newTestWorkspace(t, l.dir, "main")

	bundle, err := render.ThrowawaySecrets(v.TalosVersion)
	if err != nil {
		t.Fatal(err)
	}

	data, err := v1alpha1.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
		t.Fatal(err)
	}

	names, err := parseNodes("3", nil)
	if err != nil {
		t.Fatal(err)
	}

	for i, n := range names[:count] {
		token, err := w.NodeToken(n)
		if err != nil {
			t.Fatal(err)
		}

		address := netip.AddrFrom4([4]byte{192, 0, 2, byte(101 + i)}).String()
		l.machines = append(l.machines, &bootedMachine{uuid: []string{uuid1, uuid2, testUUID}[i], token: token, address: address, disks: h5Disks(t)})
	}

	l.ask()

	return l
}

func (l *lab) git(args ...string) string {
	l.t.Helper()

	out, err := exec.Command("git", append([]string{"-C", l.dir}, args...)...).CombinedOutput()
	if err != nil {
		l.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}

	return string(out)
}

// ask has each machine that runs no config ask Thyra for one.
func (l *lab) ask() {
	for _, m := range l.machines {
		if m.config != nil {
			continue
		}

		req, _ := http.NewRequest(http.MethodGet, l.srv.URL+"/v1/config?uuid="+m.uuid+"&token="+m.token, nil)
		req.Header.Set("From", m.address)

		resp, err := l.srv.Client().Do(req)
		if err != nil {
			l.t.Fatal(err)
		}

		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()

		if err != nil {
			l.t.Fatal(err)
		}

		if resp.StatusCode == http.StatusOK {
			l.take(m, body)
		}
	}
}

// take makes a machine run with config: it installs if that picks a disk, and moves to the
// static address in it.
func (l *lab) take(m *bootedMachine, config []byte) {
	m.config = config

	cfg, err := configloader.NewFromBytes(config)
	if err != nil {
		l.t.Fatal(err)
	}

	_, picked, err := hardware.InstallDisks(cfg, m.disks)
	if err != nil {
		l.t.Fatal(err)
	}

	if len(picked) > 0 {
		m.wiped = append(m.wiped, picked[0].ID)
	}

	for _, link := range cfg.NetworkCommonLinkConfigs() {
		for _, a := range link.Addresses() {
			m.address = a.Address().Addr().String()
		}
	}
}

// restart switches a machine off and on: its config was in memory, unless it installed. It
// asks Thyra again.
func (l *lab) restart(m *bootedMachine) {
	m.config = nil
	l.ask()
}

// at is the machine whose Talos API answers to keys at address.
func (l *lab) at(keys *secrets.Bundle, address string) (*bootedMachine, error) {
	l.ask()

	for _, m := range l.machines {
		if m.address != address || m.config == nil {
			continue
		}

		cfg, err := configloader.NewFromBytes(m.config)
		if err != nil {
			return nil, err
		}

		if !bytes.Equal(cfg.Machine().Security().IssuingCA().Crt, keys.Certs.OS.Crt) {
			return nil, errors.New("x509: certificate signed by unknown authority")
		}

		return m, nil
	}

	return nil, errors.New("connection refused")
}

func (l *lab) look(_ context.Context, keys *secrets.Bundle, name, address string) (*machineHardware, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	m, err := l.at(keys, address)
	if err != nil {
		return nil, err
	}

	rep, err := hardware.FromTalos(context.Background(), h5(l.t), name)
	if err != nil {
		return nil, err
	}

	rep.Disks = m.disks

	return &machineHardware{report: rep, aliases: map[string]string{}, lease: lease{
		link: "enp2s0", mac: "00:1e:06:45:e1:44", address: netip.MustParsePrefix(address + "/24"), gateway: netip.MustParseAddr("192.0.2.1"),
	}}, nil
}

func (l *lab) apply(_ context.Context, keys *secrets.Bundle, address string, config []byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.cut == "apply" {
		return errStop
	}

	m, err := l.at(keys, address)
	if err == nil {
		l.take(m, config)
	}

	return err
}

func (l *lab) installed(_ context.Context, keys *secrets.Bundle, address string) (*runtimeres.UnattendedInstallStatusSpec, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.cut != "" {
		return nil, errStop
	}

	m, err := l.at(keys, address)
	if err != nil {
		return nil, err
	}

	if len(m.wiped) == 0 {
		return &runtimeres.UnattendedInstallStatusSpec{Phase: runtimeres.UnattendedInstallPhasePending}, nil
	}

	return &runtimeres.UnattendedInstallStatusSpec{Phase: runtimeres.UnattendedInstallPhaseInstalled}, nil
}

// run is thyra bootstrap from the questions on, without its ISOs, installers and
// Kubernetes: a new run each time, with the answers it gets.
func (l *lab) run(names []string, answers ...string) (*bootstrapper, error) {
	b := &bootstrapper{
		o: &bootstrapOptions{timeout: time.Minute, controlPlanes: 1}, g: gitRepo{dir: l.dir}, w: newTestWorkspace(l.t, l.dir, "main"),
		p:      &prompter{in: bufio.NewReader(strings.NewReader(strings.Join(answers, "\n") + "\n")), out: io.Discard, tty: true},
		client: &client{base: l.srv.URL, token: testAdminToken, http: l.srv.Client()},
		look:   l.look, apply: l.apply, installed: l.installed,
	}

	ctx := context.Background()

	for _, step := range []func() error{
		b.reload, b.resume,
		func() error { return b.settleRoles(names) },
		b.checkConfigs,
		func() error { return b.commitAndPush("thyra bootstrap: cluster home") },
		func() error { return b.enrol(ctx, names, nil) },
		func() error { return b.settle(ctx) },
		func() error { return b.install(ctx, render.RoleControlPlane) },
		func() error { return b.install(ctx, render.RoleWorker) },
	} {
		if err := step(); err != nil {
			return b, err
		}
	}

	if left, err := io.ReadAll(b.p.in); err != nil || strings.TrimSpace(string(left)) != "" {
		l.t.Errorf("answers left over: %q, %v", left, err)
	}

	return b, nil
}

// wantInstalled checks that each machine installed once, on its Kingston.
func (l *lab) wantInstalled() {
	l.t.Helper()

	for _, m := range l.machines {
		if !slices.Equal(m.wiped, []string{"nvme1n1"}) {
			l.t.Errorf("the machine at %s wiped %v, want nvme1n1 once", m.address, m.wiped)
		}
	}

	if left, _ := filepath.Glob(filepath.Join(l.dir, ".thyra", workspace.WaitingDir, "*")); len(left) > 0 {
		l.t.Errorf("still waiting: %v", left)
	}

	if s := l.git("status", "--porcelain"); s != "" {
		l.t.Errorf("not committed:\n%s", s)
	}
}

// Answers, in the order bootstrap asks. The scaffold's selector picks both NVMe drives of an
// H5, so it asks for the disk on the first machine; the second then has nothing to ask.
const (
	commitCluster  = "y"
	theKingston    = "3" // after mmcblk0 and nvme0n1
	nameCeph       = "ceph"
	nameLAN        = "" // the default for the link that reached Thyra
	everyExtension = "y"
	noWatchdog     = "n"
	wipe           = "y"
	commitMachines = "y"
)

// A new cluster of a control plane and a worker, with static addresses: every question
// comes while the disks are untouched, and then each machine installs once, on its own disk.
func TestBootstrapNewMachines(t *testing.T) {
	l := newLab(t, true, 2)

	b, err := l.run([]string{"node-1", "node-2"}, commitCluster,
		theKingston, nameCeph, nameLAN, everyExtension, noWatchdog,
		"192.0.2.11/24", "", "", "192.0.2.12/24", "", "",
		wipe, commitMachines)
	if err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()

	if got := strings.Split(strings.TrimSpace(l.git("log", "--format=%s")), "\n"); len(got) != 2 || got[0] != "thyra bootstrap: enrol node-1, node-2" {
		t.Errorf("commits: %q", got)
	}

	if got := b.inv.Cluster.Endpoint; got != "https://192.0.2.11:6443" {
		t.Errorf("endpoint %s, want node-1's static address", got)
	}

	for i, want := range []render.Machine{
		{Name: "node-1", Role: render.RoleControlPlane, UUID: uuid1, Address: "192.0.2.11"},
		{Name: "node-2", Role: render.RoleWorker, UUID: uuid2, Address: "192.0.2.12"},
	} {
		m, ok := b.inv.Machine(want.Name)
		if !ok || m.Role != want.Role || m.UUID != want.UUID || m.Address != want.Address || m.TokenSHA256 != HashToken(l.machines[i].token) {
			t.Errorf("%s: %+v", want.Name, m)
		}

		if got := l.machines[i].address; got != want.Address {
			t.Errorf("%s is at %s, want %s", want.Name, got, want.Address)
		}
	}

	if got := b.inv.Spec.Talos.Schematic.Customization.SystemExtensions.OfficialExtensions; !slices.Contains(got, "siderolabs/intel-ucode") {
		t.Errorf("cluster.yaml's extensions: %v", got)
	}

	// Again: nothing to ask, to install or to commit.
	if _, err := l.run([]string{"node-1", "node-2"}); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
}

// Without a yes nothing is wiped and no Machine is written. The next run asks about the same
// machines again, also about one that was switched off and on in between.
func TestBootstrapGoesOnWithWaitingMachines(t *testing.T) {
	l := newLab(t, false, 2)
	names := []string{"node-1", "node-2"}

	_, err := l.run(names, commitCluster, theKingston, nameCeph, nameLAN, everyExtension, noWatchdog, "n")
	if err == nil || !strings.Contains(err.Error(), "every disk as it was") {
		t.Fatalf("err %v", err)
	}

	for _, m := range l.machines {
		if len(m.wiped) > 0 {
			t.Fatalf("wiped %v without a yes", m.wiped)
		}
	}

	if files, _ := filepath.Glob(filepath.Join(l.dir, "machineconfig/machines/*.yaml")); len(files) > 0 {
		t.Errorf("written without a yes: %v", files)
	}

	l.restart(l.machines[1])

	// Go on with them, commit what the first run settled, no watchdog, wipe, commit.
	if _, err := l.run(nil, "y", "y", noWatchdog, wipe, commitMachines); err != nil {
		t.Fatal(err)
	}

	l.wantInstalled()
}

// A bootstrap that stops once the machines are in git has nothing left to ask: the next one
// hands them their configs if they haven't got them, also after they were switched off and on.
func TestBootstrapHandsOverLater(t *testing.T) {
	for cut, restarts := range map[string]bool{"apply": true, "installed": false} {
		t.Run("cut at "+cut, func(t *testing.T) {
			l := newLab(t, false, 2)
			l.cut = cut

			_, err := l.run([]string{"node-1", "node-2"}, commitCluster,
				theKingston, nameCeph, nameLAN, everyExtension, noWatchdog, wipe, commitMachines)
			if !errors.Is(err, errStop) {
				t.Fatalf("err %v", err)
			}

			l.cut = ""

			if restarts {
				l.restart(l.machines[1])
			}

			if _, err := l.run(nil); err != nil {
				t.Fatal(err)
			}

			l.wantInstalled()
		})
	}
}

// "No" forgets the machines that wait: they are new again, once they ask. A machine whose
// name another one got meanwhile is forgotten without a question.
func TestResumeForgets(t *testing.T) {
	l := newLab(t, false, 2)

	if _, err := l.run([]string{"node-1", "node-2"}, commitCluster, theKingston, nameCeph, nameLAN, everyExtension, noWatchdog, "n"); err == nil {
		t.Fatal("went on without a yes")
	}

	docs := testdocs.Machines(testdocs.M{Name: "node-2", Role: render.RoleWorker, UUID: "another"})
	if err := os.WriteFile(filepath.Join(l.dir, "machineconfig/machines/node-2.yaml"), []byte(docs), 0o644); err != nil {
		t.Fatal(err)
	}

	b := &bootstrapper{w: newTestWorkspace(t, l.dir, "main"), p: &prompter{in: bufio.NewReader(strings.NewReader("n\n")), out: io.Discard, tty: true}}
	if err := setEndpoint(filepath.Join(b.w.ClusterDir(), render.ClusterFile), "https://192.0.2.10:6443"); err != nil {
		t.Fatal(err)
	}

	if err := b.reload(); err != nil {
		t.Fatal(err)
	}

	if err := b.resume(); err != nil {
		t.Fatal(err)
	}

	if len(b.waiting) > 0 || !slices.Equal(b.missing([]string{"node-1", "node-2"}), []string{"node-1"}) {
		t.Errorf("waiting %v, missing %v", b.waiting, b.missing([]string{"node-1", "node-2"}))
	}

	if left, _ := filepath.Glob(b.w.File(workspace.WaitingDir, "*")); len(left) > 0 {
		t.Errorf("kept %v", left)
	}
}
