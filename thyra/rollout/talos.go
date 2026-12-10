package rollout

import (
	"context"
	stdx509 "crypto/x509"
	"fmt"
	"strings"
	"time"

	"github.com/siderolabs/crypto/x509"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	"k8s.io/client-go/rest"
)

// CredentialTTL is how long the certificates a sync mints from the bundle are valid.
// They are kept in memory only, and Talos can't revoke a client certificate, so short.
const CredentialTTL = 2 * time.Hour

// AdminTalosConfig mints a short-lived os:admin client certificate from the bundle.
func AdminTalosConfig(bundle *secrets.Bundle, endpoints []string) (*clientconfig.Config, error) {
	crt, err := bundle.GenerateTalosAPIClientCertificateWithTTL(role.MakeSet(role.Admin), CredentialTTL)
	if err != nil {
		return nil, err
	}

	return clientconfig.NewConfig("thyra", endpoints, bundle.Certs.OS.Crt, crt), nil
}

// AdminKubeConfig mints a short-lived cluster-admin client certificate from the bundle's
// Kubernetes CA, for the API server at endpoint.
func AdminKubeConfig(bundle *secrets.Bundle, endpoint string) (*rest.Config, error) {
	ca, err := x509.NewCertificateAuthorityFromCertificateAndKey(bundle.Certs.K8s)
	if err != nil {
		return nil, err
	}

	now := time.Now()

	kp, err := x509.NewKeyPair(ca,
		x509.CommonName("thyra"),
		x509.Organization("system:masters"),
		x509.NotBefore(now.Add(-time.Minute)),
		x509.NotAfter(now.Add(CredentialTTL)),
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

func (n *talosNode) DryRun(ctx context.Context, config []byte) (string, bool, error) {
	resp, err := n.c.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data:   config,
		Mode:   machineapi.ApplyConfigurationRequest_AUTO,
		DryRun: true,
	})
	if err != nil {
		return "", false, err
	}

	var details []string
	for _, m := range resp.GetMessages() {
		details = append(details, m.GetModeDetails())
	}

	text := strings.Join(details, "\n")

	// Talos says "No changes." in place of the diff when the documents are the same.
	return text, !strings.Contains(text, "\nNo changes."), nil
}

func (n *talosNode) Apply(ctx context.Context, config []byte) error {
	_, err := n.c.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
		Data: config,
		Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
	})

	return err
}

func (n *talosNode) Close() error { return n.c.Close() }
