package rollout

import (
	"context"
	stdx509 "crypto/x509"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/siderolabs/crypto/x509"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	runtimeres "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"google.golang.org/protobuf/types/known/durationpb"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/vehagn/thyra/thyra/render"
)

// CredentialTTL is how long the certificates minted from the bundle for one task are
// valid. They are kept in memory only, and Talos can't revoke a client certificate, so
// short.
const CredentialTTL = 2 * time.Hour

// SyncTTL is how long the certificates a sync of n machines mints are valid: it takes them
// one at a time, and each may wait out the gates' and the drain's timeouts and a reboot.
func SyncTTL(n int) time.Duration { return CredentialTTL * time.Duration(1+n) }

// TalosConfig mints a short-lived client certificate with roles from the bundle.
func TalosConfig(bundle *secrets.Bundle, endpoints []string, roles ...role.Role) (*clientconfig.Config, error) {
	return TalosConfigFor(bundle, "thyra", endpoints, CredentialTTL, roles...)
}

// TalosConfigFor mints a client certificate with roles that lasts ttl, as a talosconfig
// with one context.
func TalosConfigFor(bundle *secrets.Bundle, context string, endpoints []string, ttl time.Duration, roles ...role.Role) (*clientconfig.Config, error) {
	crt, err := bundle.GenerateTalosAPIClientCertificateWithTTL(role.MakeSet(roles...), ttl)
	if err != nil {
		return nil, err
	}

	return clientconfig.NewConfig(context, endpoints, bundle.Certs.OS.Crt, crt), nil
}

// AdminKube is a cluster-admin client for the API server at endpoint, minted from the bundle for
// an hour.
func AdminKube(bundle *secrets.Bundle, endpoint string) (kubernetes.Interface, error) {
	rc, err := AdminKubeConfigFor(bundle, endpoint, time.Hour)
	if err != nil {
		return nil, err
	}

	rc.Timeout = 30 * time.Second

	return kubernetes.NewForConfig(rc)
}

// AdminKubeConfigFor mints a cluster-admin client certificate that lasts ttl from the
// bundle's Kubernetes CA, for the API server at endpoint.
func AdminKubeConfigFor(bundle *secrets.Bundle, endpoint string, ttl time.Duration) (*rest.Config, error) {
	ca, err := x509.NewCertificateAuthorityFromCertificateAndKey(bundle.Certs.K8s)
	if err != nil {
		return nil, err
	}

	now := time.Now()

	kp, err := x509.NewKeyPair(ca,
		x509.CommonName("thyra"),
		x509.Organization("system:masters"),
		x509.NotBefore(now.Add(-time.Minute)),
		x509.NotAfter(now.Add(ttl)),
		x509.KeyUsage(stdx509.KeyUsageDigitalSignature),
		x509.ExtKeyUsage([]stdx509.ExtKeyUsage{stdx509.ExtKeyUsageClientAuth}),
	)
	if err != nil {
		return nil, err
	}

	pem := x509.NewCertificateAndKeyFromKeyPair(kp)

	return &rest.Config{
		Host:    endpoint,
		Timeout: 10 * time.Second,
		TLSClientConfig: rest.TLSClientConfig{
			CAData:   bundle.Certs.K8s.Crt,
			CertData: pem.Crt,
			KeyData:  pem.Key,
		},
	}, nil
}

// TalosMachines reaches machines with a talosconfig, each at its own address.
type TalosMachines struct {
	Config *clientconfig.Config
	// Timeout bounds the reachability check. Default 10s.
	Timeout time.Duration
}

// AdminMachines reaches machines with a short-lived os:admin client certificate from the bundle.
func AdminMachines(bundle *secrets.Bundle) (*TalosMachines, error) {
	cfg, err := TalosConfig(bundle, nil, role.Admin)

	return &TalosMachines{Config: cfg}, err
}

// Node connects to the machine at address.
func (t *TalosMachines) Node(ctx context.Context, address string) (Node, error) {
	c, err := talosclient.New(ctx, talosclient.WithConfig(t.Config), talosclient.WithEndpoints(address))
	if err != nil {
		return nil, err
	}

	timeout := t.Timeout
	if timeout == 0 {
		timeout = 10 * time.Second
	}

	return &talosNode{c: c, timeout: timeout}, nil
}

type talosNode struct {
	c       *talosclient.Client
	timeout time.Duration
}

func (n *talosNode) Version(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	resp, err := n.c.Version(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotReachable, err)
	}

	for _, m := range resp.GetMessages() {
		return m.GetVersion().GetTag(), nil
	}

	return "", fmt.Errorf("%w: empty version answer", ErrNotReachable)
}

func (n *talosNode) UUID(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	si, err := safe.StateGetByID[*hardware.SystemInformation](ctx, n.c.State(), hardware.SystemInformationID)

	switch {
	case state.IsNotFoundError(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("%w: reading its UUID: %w", ErrNotReachable, err)
	}

	return si.TypedSpec().UUID, nil
}

func (n *talosNode) DryRun(ctx context.Context, config []byte) (bool, error) {
	resp, err := n.c.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data:   config,
		Mode:   machineapi.ApplyConfigurationRequest_AUTO,
		DryRun: true,
	})
	if err != nil {
		return false, err
	}

	var details []string
	for _, m := range resp.GetMessages() {
		details = append(details, m.GetModeDetails())
	}

	// Talos says "No changes." in place of the diff when the documents are the same. The diff
	// itself goes nowhere: it has the lines around a change, and those may be the cluster's keys.
	return !strings.Contains(strings.Join(details, "\n"), "\nNo changes."), nil
}

// KubernetesVersion reads the live machine config (os:admin: it is sensitive) for the
// Kubernetes version the machine runs.
func (n *talosNode) KubernetesVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	mc, err := safe.StateGetByID[*configres.MachineConfig](ctx, n.c.State(), configres.ActiveID)
	if err != nil {
		return "", fmt.Errorf("reading the live config: %w", err)
	}

	return render.KubernetesVersion(mc.Config())
}

func (n *talosNode) Apply(ctx context.Context, config []byte) error {
	_, err := n.c.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: config,
		Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
	})

	return err
}

func (n *talosNode) Config(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	mc, err := safe.StateGetByID[*configres.MachineConfig](ctx, n.c.State(), configres.ActiveID)
	if err != nil {
		return nil, fmt.Errorf("reading the live config: %w", err)
	}

	return mc.Provider().Bytes()
}

func (n *talosNode) Compare(ctx context.Context, config []byte) (render.Change, error) {
	live, err := n.Config(ctx)
	if err != nil {
		return render.Change{}, err
	}

	return render.Compare(live, config)
}

// Try doesn't wait long for the answer: the change may take the machine off the address it
// was asked at.
func (n *talosNode) Try(ctx context.Context, config []byte, revert time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	_, err := n.c.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data:           config,
		Mode:           machineapi.ApplyConfigurationRequest_TRY,
		TryModeTimeout: durationpb.New(revert),
	})

	return err
}

func (n *talosNode) BootID(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	r, err := n.c.Read(ctx, "/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	defer r.Close()

	id, err := io.ReadAll(io.LimitReader(r, 128))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(id)), nil
}

func (n *talosNode) Extensions(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	list, err := safe.StateListAll[*runtimeres.ExtensionStatus](ctx, n.c.State())
	if err != nil {
		return nil, err
	}

	var out []string

	for es := range list.All() {
		if name := es.TypedSpec().Metadata.Name; name != "schematic" {
			out = append(out, name)
		}
	}

	return out, nil
}

// upgradeTimeout bounds pulling the installer, and running it.
const upgradeTimeout = 15 * time.Minute

// installerContainerd is Talos's own containerd: with SELinux enforced, the installer may not run
// in the pods' one.
func installerContainerd() *common.ContainerdInstance {
	return &common.ContainerdInstance{
		Driver:    common.ContainerDriver_CONTAINERD,
		Namespace: common.ContainerdNamespace_NS_SYSTEM,
	}
}

func (n *talosNode) Pull(ctx context.Context, image string) error {
	ctx, cancel := context.WithTimeout(ctx, upgradeTimeout)
	defer cancel()

	_, err := n.pull(ctx, image)

	return err
}

// Install pulls the installer again, which is quick when the machine still has it: a drain may
// take long enough for Talos to have thrown it out.
func (n *talosNode) Install(ctx context.Context, image string) error {
	ctx, cancel := context.WithTimeout(ctx, upgradeTimeout)
	defer cancel()

	pulled, err := n.pull(ctx, image)
	if err != nil {
		return fmt.Errorf("pull: %w", err)
	}

	return n.install(ctx, pulled)
}

// Restart doesn't have Talos check etcd first, so that's up to the gates.
func (n *talosNode) Restart(ctx context.Context, powercycle bool) error {
	mode := machineapi.RebootRequest_DEFAULT
	if powercycle {
		mode = machineapi.RebootRequest_POWERCYCLE
	}

	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	return n.c.Reboot(ctx, talosclient.WithRebootMode(mode))
}

// pull returns the name that the machine stores image under, which isn't always the one we
// asked for (name:tag@digest becomes name@digest).
func (n *talosNode) pull(ctx context.Context, image string) (_ string, err error) {
	defer func() {
		if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("the machine didn't manage to do that within %s. Make sure that it can reach the registry, and that its login works (%w)", upgradeTimeout, err)
		}
	}()

	stream, err := n.c.ImageService().Pull(ctx, &machineapi.ImageServicePullRequest{Containerd: installerContainerd(), ImageRef: image})
	if err != nil {
		return "", err
	}

	name := ""

	for {
		resp, err := stream.Recv()

		switch {
		case errors.Is(err, io.EOF) && name == "":
			return "", errors.New("the machine didn't say what it pulled")
		case errors.Is(err, io.EOF):
			return name, nil
		case err != nil:
			return "", err
		}

		if got := resp.GetName(); got != "" {
			name = got
		}
	}
}

// install runs the installer, and fails with the last lines it wrote if that does.
func (n *talosNode) install(ctx context.Context, image string) error {
	stream, err := n.c.LifecycleService().Upgrade(ctx, &machineapi.LifecycleServiceUpgradeRequest{
		Containerd: installerContainerd(),
		Source:     &machineapi.InstallArtifactsSource{ImageName: image},
	})
	if err != nil {
		return err
	}

	var (
		said   []string
		exited *machineapi.LifecycleServiceInstallProgress_ExitCode
	)

	for {
		resp, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return err
		}

		switch progress := resp.GetProgress().GetResponse().(type) {
		case *machineapi.LifecycleServiceInstallProgress_Message:
			said = append(said, strings.TrimSpace(progress.Message))
			said = said[max(0, len(said)-5):]
		case *machineapi.LifecycleServiceInstallProgress_ExitCode:
			exited = progress
		}
	}

	switch {
	case exited == nil:
		return errors.New("the machine didn't say how the installer went")
	case exited.ExitCode != 0:
		return fmt.Errorf("the installer failed with exit code %d: %s", exited.ExitCode, strings.Join(said, " / "))
	}

	return nil
}

// Ready reads Talos's machine status (its services, static pods and Kubernetes node) and
// whether every static pod runs its current manifest. The machine status alone stays
// ready while kubelet hasn't yet restarted a static pod whose manifest changed.
func (n *talosNode) Ready(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	ms, err := safe.StateGetByID[*runtimeres.MachineStatus](ctx, n.c.State(), runtimeres.MachineStatusID)
	if err != nil {
		return "", fmt.Errorf("reading the machine status: %w", err)
	}

	spec := ms.TypedSpec()
	if spec.Stage != runtimeres.MachineStageRunning {
		return "stage " + spec.Stage.String(), nil
	}

	if !spec.Status.Ready {
		var unmet []string
		for _, c := range spec.Status.UnmetConditions {
			unmet = append(unmet, c.Name+": "+c.Reason)
		}

		return "not ready (" + strings.Join(unmet, "; ") + ")", nil
	}

	pending, err := staticPodsPending(ctx, n.c.State())
	if err != nil {
		return "", err
	}

	if pending != "" {
		return "static pods rolling out (" + pending + ")", nil
	}

	return "", nil
}

func (n *talosNode) EtcdMembers(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, n.timeout)
	defer cancel()

	resp, err := n.c.EtcdMemberList(ctx, &machineapi.EtcdMemberListRequest{})
	if err != nil {
		return nil, err
	}

	var out []string

	for _, msg := range resp.GetMessages() {
		for _, m := range msg.GetMembers() {
			out = append(out, m.GetHostname())
		}
	}

	return out, nil
}

func (n *talosNode) Bootstrap(ctx context.Context) error {
	return n.c.Bootstrap(ctx, &machineapi.BootstrapRequest{})
}

func (n *talosNode) Restore(ctx context.Context, snapshot io.Reader) error {
	if _, err := n.c.EtcdRecover(ctx, snapshot); err != nil {
		return err
	}

	return n.c.Bootstrap(ctx, &machineapi.BootstrapRequest{RecoverEtcd: true})
}

// Snapshotter is a node that can stream an etcd snapshot.
type Snapshotter interface {
	Snapshot(ctx context.Context, w io.Writer) (int64, error)
}

// Snapshot streams an etcd snapshot from this machine to w.
func (n *talosNode) Snapshot(ctx context.Context, w io.Writer) (int64, error) {
	r, err := n.c.EtcdSnapshot(ctx, &machineapi.EtcdSnapshotRequest{})
	if err != nil {
		return 0, err
	}
	defer r.Close()

	return io.Copy(w, r)
}

func (n *talosNode) Close() error { return n.c.Close() }

// AdminTalosAt is a client for the Talos API of the machine at address, with keys.
func AdminTalosAt(ctx context.Context, keys *secrets.Bundle, address string) (*talosclient.Client, context.Context, error) {
	cfg, err := TalosConfig(keys, []string{address}, role.Admin)
	if err != nil {
		return nil, nil, err
	}

	c, err := talosclient.New(ctx, talosclient.WithConfig(cfg), talosclient.WithEndpoints(address))

	return c, talosclient.WithNode(ctx, address), err
}

// AdminNode is a machine in the cluster, once it has shown that it is that machine.
func AdminNode(ctx context.Context, keys *secrets.Bundle, m render.Machine) (Node, error) {
	machines, err := AdminMachines(keys)
	if err != nil {
		return nil, err
	}

	node, _, err := Reach(ctx, machines, m)

	return node, err
}

// AdminTalos is a client for the Talos API of a machine in the cluster, once it has shown that it
// is that machine.
func AdminTalos(ctx context.Context, keys *secrets.Bundle, m render.Machine) (*talosclient.Client, context.Context, error) {
	node, err := AdminNode(ctx, keys, m)
	if err != nil {
		return nil, nil, err
	}

	node.Close()

	return AdminTalosAt(ctx, keys, m.Address)
}
