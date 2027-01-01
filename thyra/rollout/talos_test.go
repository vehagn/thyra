package rollout

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/siderolabs/talos/pkg/machinery/api/common"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/resources/hardware"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/vehagn/thyra/thyra/render"
)

func parseCert(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()

	block, _ := pem.Decode(data)
	if block == nil {
		t.Fatal("no PEM block")
	}

	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func verify(t *testing.T, leaf *x509.Certificate, caPEM []byte) {
	t.Helper()

	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(caPEM)

	if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Fatalf("not signed by the bundle's CA: %v", err)
	}

	if left := time.Until(leaf.NotAfter); left > CredentialTTL || left < CredentialTTL-time.Minute {
		t.Errorf("valid for %s, want %s", left, CredentialTTL)
	}
}

func TestAdminCredentials(t *testing.T) {
	bundle, err := render.ThrowawaySecrets("v1.14.7")
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := TalosConfig(bundle, []string{"192.0.2.11"}, role.Admin)
	if err != nil {
		t.Fatal(err)
	}

	crt, err := base64.StdEncoding.DecodeString(cfg.Contexts["thyra"].Crt)
	if err != nil {
		t.Fatal(err)
	}

	talos := parseCert(t, crt)
	verify(t, talos, bundle.Certs.OS.Crt)

	if !slices.Equal(talos.Subject.Organization, []string{"os:admin"}) {
		t.Errorf("talos roles %v", talos.Subject.Organization)
	}

	kube, err := AdminKubeConfigFor(bundle, "https://192.0.2.10:6443", CredentialTTL)
	if err != nil {
		t.Fatal(err)
	}

	k := parseCert(t, kube.CertData)
	verify(t, k, bundle.Certs.K8s.Crt)

	if k.Subject.CommonName != "thyra" || !slices.Equal(k.Subject.Organization, []string{"system:masters"}) {
		t.Errorf("kube subject %v", k.Subject)
	}
}

// A machine that its firmware gives no UUID has none to go by, which is no failure.
func TestUUID(t *testing.T) {
	ctx := context.Background()
	st := state.WrapCore(inmem.NewState())
	node := &talosNode{c: &talosclient.Client{COSI: st}, timeout: time.Second} //nolint:staticcheck // State only reads it

	if uuid, err := node.UUID(ctx); uuid != "" || err != nil {
		t.Errorf("without one: %q, %v", uuid, err)
	}

	si := hardware.NewSystemInformation(hardware.SystemInformationID)
	si.TypedSpec().UUID = "03000200-0400-0500-0006-000700080001"

	if err := st.Create(ctx, si); err != nil {
		t.Fatal(err)
	}

	if uuid, err := node.UUID(ctx); uuid != si.TypedSpec().UUID || err != nil {
		t.Errorf("got %q, %v", uuid, err)
	}
}

// upgraded is a machine that takes an upgrade, and notes what it was asked for.
type upgraded struct {
	pullErr error
	// exits has the installer exit with this; -1 has the machine leave it out.
	exits int32
	did   []string
}

type (
	machineService struct {
		machineapi.UnimplementedMachineServiceServer
		*upgraded
	}
	imageService struct {
		machineapi.UnimplementedImageServiceServer
		*upgraded
	}
	lifecycleService struct {
		machineapi.UnimplementedLifecycleServiceServer
		*upgraded
	}
)

func (u *upgraded) asked(what string, c *common.ContainerdInstance) {
	u.did = append(u.did, what+" in "+c.GetDriver().String()+"/"+c.GetNamespace().String())
}

func (u imageService) Pull(req *machineapi.ImageServicePullRequest, ss grpc.ServerStreamingServer[machineapi.ImageServicePullResponse]) error {
	u.asked("pull "+req.GetImageRef(), req.GetContainerd())

	if u.pullErr != nil {
		return u.pullErr
	}

	if err := ss.Send(&machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_PullProgress{}}); err != nil {
		return err
	}

	return ss.Send(&machineapi.ImageServicePullResponse{Response: &machineapi.ImageServicePullResponse_Name{Name: "stored"}})
}

func (u lifecycleService) Upgrade(req *machineapi.LifecycleServiceUpgradeRequest, ss grpc.ServerStreamingServer[machineapi.LifecycleServiceUpgradeResponse]) error {
	u.asked("install "+req.GetSource().GetImageName(), req.GetContainerd())

	if err := ss.Send(&machineapi.LifecycleServiceUpgradeResponse{Progress: &machineapi.LifecycleServiceInstallProgress{
		Response: &machineapi.LifecycleServiceInstallProgress_Message{Message: "no space left\n"},
	}}); err != nil || u.exits < 0 {
		return err
	}

	return ss.Send(&machineapi.LifecycleServiceUpgradeResponse{Progress: &machineapi.LifecycleServiceInstallProgress{
		Response: &machineapi.LifecycleServiceInstallProgress_ExitCode{ExitCode: u.exits},
	}})
}

func (u machineService) Reboot(_ context.Context, req *machineapi.RebootRequest) (*machineapi.RebootResponse, error) {
	u.did = append(u.did, "restart "+req.GetMode().String())

	return &machineapi.RebootResponse{}, nil
}

// A machine only restarts once the installer has gone well.
func TestTalosUpgrade(t *testing.T) {
	pull, install := "pull asked:v1 in CONTAINERD/NS_SYSTEM", "install stored in CONTAINERD/NS_SYSTEM"

	for name, tc := range map[string]struct {
		machine    *upgraded
		powercycle bool
		did        []string
		err        string
	}{
		"goes well":    {machine: &upgraded{}, did: []string{pull, pull, install, "restart DEFAULT"}},
		"powercycle":   {machine: &upgraded{}, powercycle: true, did: []string{pull, pull, install, "restart POWERCYCLE"}},
		"can't pull":   {machine: &upgraded{pullErr: status.Error(codes.NotFound, "no such image")}, did: []string{pull}, err: "no such image"},
		"can't write":  {machine: &upgraded{exits: 1}, did: []string{pull, pull, install}, err: "exit code 1: no space left"},
		"doesn't tell": {machine: &upgraded{exits: -1}, did: []string{pull, pull, install}, err: "didn't say how the installer went"},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := net.Listen("unix", filepath.Join(t.TempDir(), "s")) // macOS only takes about 100 characters
			if err != nil {
				t.Fatal(err)
			}

			srv := grpc.NewServer()
			machineapi.RegisterMachineServiceServer(srv, machineService{upgraded: tc.machine})
			machineapi.RegisterImageServiceServer(srv, imageService{upgraded: tc.machine})
			machineapi.RegisterLifecycleServiceServer(srv, lifecycleService{upgraded: tc.machine})

			go srv.Serve(l)

			c, err := talosclient.New(t.Context(), talosclient.WithUnixSocket(l.Addr().String()),
				talosclient.WithGRPCDialOptions(grpc.WithTransportCredentials(insecure.NewCredentials())))
			if err != nil {
				t.Fatal(err)
			}

			node := &talosNode{c: c, timeout: 10 * time.Second}

			if err = node.Pull(t.Context(), "asked:v1"); err == nil {
				err = node.Install(t.Context(), "asked:v1")
			}

			if err == nil {
				err = node.Restart(t.Context(), tc.powercycle)
			}

			c.Close()
			srv.GracefulStop()

			if (err == nil) != (tc.err == "") || err != nil && !strings.Contains(err.Error(), tc.err) {
				t.Errorf("%v, want %q", err, tc.err)
			}

			if !slices.Equal(tc.machine.did, tc.did) {
				t.Errorf("did %q, want %q", tc.machine.did, tc.did)
			}
		})
	}
}
