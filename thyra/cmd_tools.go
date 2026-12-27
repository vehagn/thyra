package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/bootmedium"
	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/schematic"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The Image Factory, for thyra talos schematic --register.
const defaultFactory = "https://factory.talos.dev"

// cmdTalosKeys makes the Secure Boot signing keys, once.
func cmdTalosKeys(fs *flag.FlagSet) runIn {
	cn := fs.String("common-name", "Talos Secure Boot", "the signing certificate's common name")
	out := fs.String("out", "", "folder for the keys (default: .thyra/secureboot)")

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		if *out == "" {
			*out = w.File(workspace.SecureBootDir)
		}

		if err := keys.SecureBootKeys(*out, *cn); err != nil {
			return err
		}

		ui.Item(*out+"/", "uki-signing-key.pem, uki-signing-cert.pem, pcr-signing-key.pem")
		ui.Warn("Make sure to back these up. A machine with these keys in its firmware won't boot anything else, and you need them to unlock disks that are sealed with its TPM")

		return nil
	}
}

// cmdSchematic prints the Cluster's schematic, its ID, or registers it with the Image
// Factory so that the Factory serves its installer.
func cmdSchematic(fs *flag.FlagSet) runIn {
	id := fs.Bool("id", false, "print the schematic's ID")
	register := fs.Bool("register", false, "register it with the Image Factory (--factory), so that it builds the installer")
	factory := fs.String("factory", env("TALOS_FACTORY_URL", defaultFactory), "the Image Factory (TALOS_FACTORY_URL)")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		sid, err := inv.Spec.Talos.SchematicID()
		if err != nil {
			return err
		}

		if *register {
			// HeimdallOS has no Image Factory: one of your own still takes --factory.
			if d := distro.MustGet(inv.Spec.Talos.Distribution); !d.HasFactory() && *factory == defaultFactory {
				return fmt.Errorf("%s doesn't have an Image Factory. The machines install from spec.talos.installer instead, "+
					"which you can build with thyra talos installer. If you run your own Factory, you can point to it with --factory", d.Title)
			}

			targets, err := installerTargets(inv)
			if err != nil {
				return err
			}

			for _, t := range targets {
				if err := registerTarget(ctx, *factory, inv, t); err != nil {
					return err
				}
			}

			return nil
		}

		if *id {
			fmt.Println(sid)

			return nil
		}

		data, err := inv.Spec.Talos.Schematic.Marshal()
		if err != nil {
			return err
		}

		_, err = os.Stdout.Write(data)

		return err
	}
}

// registerSchematic posts the schematic to an Image Factory and returns the ID it gives.
func registerSchematic(ctx context.Context, factory string, s *schematic.Schematic) (string, error) {
	data, err := s.Marshal()
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(factory, "/")+"/schematics", bytes.NewReader(data))
	if err != nil {
		return "", err
	}

	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("the Image Factory: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var answer struct {
		ID string `json:"id"`
	}

	if err := json.Unmarshal(body, &answer); err != nil {
		return "", fmt.Errorf("the Image Factory's answer: %w", err)
	}

	return answer.ID, nil
}

// cmdInstaller builds the installer image from installer-base and the schematic, signed
// with our keys when the Cluster has secureBoot, and pushes it.
func cmdInstaller(fs *flag.FlagSet) runIn {
	pushTo := fs.String("push-to", env("TALOS_REGISTRY", ""), "repository to push to, when you reach it at another name than the machines do (TALOS_REGISTRY; default spec.talos.installer)")
	missing := fs.Bool("missing", false, "only build the installers that aren't in the registry yet")
	machine := fs.String("machine", "", "only build the installer for this machine (default: the ones for all machines)")
	binary := fs.String("imager", "", "run this Talos imager instead of the one in a container. It's for when we're already in the imager's own container, as in the builds in the cluster (thyra talos cluster-builds)")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		// The machines' own extensions matter here, but not the documents in their classes.
		inv, err := render.LoadMachines(w.ClusterDir())
		if err != nil {
			return err
		}

		return ensureInstallers(ctx, w, inv, installerOptions{pushTo: *pushTo, rebuild: !*missing, only: *machine, imager: *binary})
	}
}

// cmdNodeISO builds a machine's boot ISO, with its token.
func cmdNodeISO(fs *flag.FlagSet) runIn {
	out := fs.String("out", "", "where to write the ISO (default .thyra/iso/<name>-<version>.iso)")
	fresh := fs.Bool("new-token", false, "give the machine a new token first, so that older ISOs of it stop working")

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) != 1 {
			return missing("the name of a machine", "thyra node iso <name> [--out <file>] [--new-token]")
		}

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		if *fresh {
			if err := newToken(w, inv, pos[0]); err != nil {
				return err
			}
		}

		if _, err := buildISO(ctx, w, &inv.Spec, w.ClusterDir(), pos[0], *out); err != nil {
			return err
		}

		token, err := w.NodeToken(pos[0])
		if err == nil {
			ui.Hint("If you write the Machine for %s yourself, it needs the token below. thyra bootstrap and thyra node add do this for you", pos[0])
			ui.Hint("tokenSha256: %s", workspace.SHA256(token))
		}

		return err
	}
}

// newToken gives an ISO a new token, and puts its hash in the Machines that had the old one.
func newToken(w *workspace.Workspace, inv *render.Inventory, name string) error {
	was := ""

	file := filepath.Join(workspace.NodesDir, name+".token")
	if t, err := w.ReadSecret(file); err == nil {
		was = workspace.SHA256(t)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	// What git has is what counts, also when the token itself is lost.
	if m, ok := inv.Machine(name); ok && m.TokenSHA256 != "" && m.TokenSHA256 != was {
		if t, err := w.ReadSecret(filepath.Join(workspace.NodesDir, sharedToken+".token")); err == nil && workspace.SHA256(t) == m.TokenSHA256 {
			return fmt.Errorf("%s has the token of the ISO that the machines share. To replace that one, use thyra node iso %s --new-token", name, sharedToken)
		}

		was = m.TokenSHA256
	}

	token, err := workspace.NewToken()
	if err != nil {
		return err
	}

	if err := workspace.WritePrivate(w.File(file), []byte(token+"\n")); err != nil {
		return err
	}

	if was == "" {
		return nil
	}

	files, err := filepath.Glob(filepath.Join(w.ClusterDir(), render.MachinesFolder, "*.yaml"))
	if err != nil {
		return err
	}

	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			return err
		}

		if !bytes.Contains(data, []byte(was)) {
			continue
		}

		// Replaced in place: the file may have comments.
		if err := os.WriteFile(f, bytes.ReplaceAll(data, []byte(was), []byte(workspace.SHA256(token))), 0o644); err != nil {
			return err
		}

		ui.OK("Put the new token's hash in %s. Commit it, since older ISOs work until then", relPath(w, f))
	}

	return nil
}

// isoPath is where a machine's ISO goes by default.
func isoPath(w *workspace.Workspace, name, version string) string {
	return w.File(workspace.ISODir, name+"-"+version+".iso")
}

// isoBuild prepares a machine's boot ISO: Talos with the schematic's extensions and kernel
// arguments, and a talos.config URL that asks Thyra for its config with the machine's
// token. The imager runs here, so the token is never sent anywhere.
func isoBuild(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir, name string) (*imager.Build, error) {
	enrolURL := spec.Enrolment.URL
	if err := checkEnrolURL(enrolURL); err != nil {
		return nil, err
	}

	token, err := w.NodeToken(name)
	if err != nil {
		return nil, err
	}

	args, err := imager.SchematicArgs(ctx, spec.Talos.ExtensionsVersionOrDefault(), &spec.Talos.Schematic)
	if err != nil {
		return nil, err
	}

	// A Thyra with a private CA: Talos trusts the CA before it fetches talos.config.
	if ca := enrolCA(w, spec, dir); ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return nil, fmt.Errorf("couldn't read the CA that the boot media trusts: %w", err)
		}

		served := w.File(workspace.CADir, keys.ServerCert)
		if err := checkServerCert(served, enrolURL); err != nil {
			return nil, err
		}

		// The machine trusts this CA alone: Thyra's certificate must come from it.
		if err := keys.CheckSignedBy(served, pem); err != nil {
			return nil, fmt.Errorf("Thyra's certificate %s doesn't come from %s, the CA that the boot medium trusts: %w", served, ca, err)
		}

		early, err := keys.TrustEarly(pem)
		if err != nil {
			return nil, err
		}

		args = append(args, "--extra-kernel-arg", "talos.config.early="+early)
	}

	b := &imager.Build{
		Distribution: spec.Talos.Distribution, TalosVersion: spec.Talos.Version, Arch: spec.Talos.ArchOrDefault(), Kind: imager.ISO,
		Out: w.File(workspace.BuildDir, "iso-"+name), SecureBootDir: w.File(workspace.SecureBootDir),
	}

	// Secure Boot: a UKI signed with our keys. Its kernel command line, token included, is
	// part of what is signed, and the ISO enrols our keys while the firmware is in setup mode.
	if spec.Talos.SecureBoot {
		if spec.Talos.Installer == "" || strings.HasPrefix(spec.Talos.Installer, "factory.talos.dev/") {
			return nil, errors.New("Secure Boot needs an installer signed with your keys. Set spec.talos.installer to a repository for it, and build it with thyra talos installer")
		}

		b.Kind = imager.SecureBootISO
		args = append(args, "--secureboot-enroll-keys", env("SECUREBOOT_ENROLL_KEYS", "force"))

		if os.Getenv("SECUREBOOT_MS_CERTS") == "true" {
			args = append(args, "--secureboot-include-well-known-certs")
		}
	}

	// A machine without a serial number (most VMs) waits 90 seconds for one before each
	// ask, so the serial can be left out. It is only shown, for a human to compare.
	serial := "&serial=${serial}"
	if !spec.Enrolment.SerialOrDefault() {
		serial = ""
	}

	args = append(args, "--extra-kernel-arg",
		"talos.config="+strings.TrimRight(enrolURL, "/")+"/v1/config?uuid=${uuid}"+serial+"&mac=${mac}&token="+token)
	b.Args = args

	return b, nil
}

// isoInputs is a fingerprint of what goes into a boot ISO: the imager, the versions, the
// kernel arguments (URL, token, CA, schematic) and the Secure Boot signing certificate.
// An ISO built with other inputs is stale.
func isoInputs(w *workspace.Workspace, b *imager.Build) string {
	h := sha256.New()
	fmt.Fprintln(h, b.Distribution, b.TalosVersion, b.Arch, b.Kind)

	for _, a := range b.Args {
		fmt.Fprintln(h, a)
	}

	if cert, err := os.ReadFile(w.File(workspace.SecureBootDir, "uki-signing-cert.pem")); err == nil && b.Kind == imager.SecureBootISO {
		h.Write(cert)
	}

	return hex.EncodeToString(h.Sum(nil))
}

// isoCurrent reports whether the ISO at path was built from what buildISO would put in
// it now, by the fingerprint written beside it.
func isoCurrent(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir, name, path string) (bool, error) {
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}

	b, err := isoBuild(ctx, w, spec, dir, name)
	if err != nil {
		return false, err
	}

	have, err := os.ReadFile(path + ".inputs")
	if errors.Is(err, os.ErrNotExist) {
		// Built before thyra noted its inputs: kept, as it may well be on a boot medium.
		ui.Hint("%s was built by an older version of Thyra, so we can't tell if it's", filepath.Base(path))
		ui.Hint("up to date. If you've changed Thyra's URL, the CA, the token, or the keys, delete it and try again")

		return true, nil
	}

	return err == nil && strings.TrimSpace(string(have)) == isoInputs(w, b), nil
}

// addChooser has an ISO ask Thyra what to do with a machine that Talos is installed on, and start its
// disk if there's no answer (bootmedium). Like what it reports, that isn't one of its inputs.
func addChooser(w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir, name string, b *imager.Build) error {
	if err := bootmedium.Ready(b.Arch); err != nil {
		ui.Warn("If the machine starts from this ISO once it's installed, it stops there, since %v", err)

		return nil
	}

	token, err := w.NodeToken(name)
	if err != nil {
		return err
	}

	conf := &protocol.Config{URL: spec.Enrolment.URL, Token: token, RestartAfter: int(spec.Enrolment.RestartAfterOrDefault().Seconds())}

	wait, err := waitForThyra(w, spec, dir, name)
	if err != nil {
		return err
	}

	if wait != nil {
		seconds := int(math.Ceil(time.Duration(*wait).Seconds())) // 0 is forever
		conf.Wait = &seconds
	}

	if ca := enrolCA(w, spec, dir); ca != "" {
		pem, err := os.ReadFile(ca)
		if err != nil {
			return err
		}

		conf.CA = string(pem)
	}

	b.Args = append(b.Args, "--extra-kernel-arg", bootmedium.KernelArg)
	b.Extra, err = bootmedium.Initramfs(b.Arch, conf)

	return err
}

// waitForThyra is how long a machine that's installed waits for us on its boot medium: what its Machine
// says, else what the Cluster does. It's nil if neither says.
func waitForThyra(w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir, name string) (*v1alpha1.Duration, error) {
	inv, err := render.LoadMachines(dir)
	if err != nil {
		return nil, err
	}

	for _, m := range inv.Machines {
		if m.Name == name && m.WaitForThyra != nil {
			return m.WaitForThyra, nil
		}
	}

	// On its way out of the cluster, to be installed again.
	if m, err := readMachine(w.File(workspace.WaitingDir, name, previousFile)); err == nil && m.Spec.WaitForThyra != nil {
		return m.Spec.WaitForThyra, nil
	}

	return spec.Enrolment.WaitForThyra, nil
}

// mediumHostname is what a machine is called while it runs from its boot medium, so that its screen and
// the network say which one it is, and that it isn't the installed one.
func mediumHostname(name string) string {
	const suffix = "-boot-iso"

	if name == sharedToken {
		name = "thyra"
	}

	return strings.TrimRight(name[:min(len(name), 63-len(suffix))], "-") + suffix
}

// buildISO builds a machine's boot ISO into out (default .thyra/iso/<name>-<version>.iso),
// with a fingerprint of its inputs beside it.
func buildISO(ctx context.Context, w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir, name, out string) (string, error) {
	b, err := isoBuild(ctx, w, spec, dir, name)
	if err != nil {
		return "", err
	}

	enrolURL := spec.Enrolment.URL

	if out == "" {
		out = isoPath(w, name, spec.Talos.Version)
	}

	// Not one of its inputs: an ISO without it works too, and may be on a boot medium already.
	inputs := isoInputs(w, b)

	sink, err := enrol.ReportsTo(enrolURL)
	if err != nil {
		return "", err
	}

	b.Args = append(b.Args, "--extra-kernel-arg", "talos.events.sink="+sink, "--extra-kernel-arg", "talos.hostname="+mediumHostname(name))

	if err := addChooser(w, spec, dir, name, b); err != nil {
		return "", err
	}

	whose := name + "'s"
	if name == sharedToken {
		whose = "the shared"
	}

	file, err := runImager(ctx, b, whose+" boot ISO")
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		return "", err
	}

	if err := os.Rename(file, out); err != nil {
		return "", err
	}

	if err := os.WriteFile(out+".inputs", []byte(inputs+"\n"), 0o600); err != nil {
		return "", err
	}

	os.RemoveAll(b.Out)
	ui.Item(out, "gets its config from "+enrolURL)
	ui.Hint("It contains %s token, so make sure to keep it to yourself", whose)

	if wait, _ := waitForThyra(w, spec, dir, name); wait != nil && *wait <= 0 {
		ui.Hint("A machine that starts from it waits for Thyra even if it's installed, also after a power cut or an upgrade")
	}

	if spec.Talos.SecureBoot {
		sid, _ := spec.Talos.SchematicID()
		ui.Hint("If the firmware is in setup mode, it also enrols your Secure Boot keys. The machines then install %s",
			render.InstallerImage(map[string]string{"TALOS_INSTALLER": spec.Talos.Installer, "SCHEMATIC_ID": sid, "TALOS_VERSION": spec.Talos.Version}))
	}

	return out, nil
}

// enrolCA is the CA file boot media trust: the Cluster's enrolment.caFile, else this
// workspace's private CA, else none.
func enrolCA(w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir string) string {
	if f := spec.Enrolment.CAFile; f != "" {
		if filepath.IsAbs(f) {
			return f
		}

		return filepath.Join(dir, f)
	}

	if w.Has(workspace.CADir, keys.CACert) {
		return w.File(workspace.CADir, keys.CACert)
	}

	return ""
}

// checkEnrolURL refuses a URL that boot media can't use.
func checkEnrolURL(raw string) error {
	u, err := url.Parse(raw)

	switch {
	case raw == "":
		return errors.New("set spec.enrolment.url in cluster.yaml to where the machines can reach Thyra, e.g. https://192.0.2.5:8443")
	case err != nil:
		return fmt.Errorf("spec.enrolment.url: %w", err)
	case u.Scheme != "https" || u.Host == "":
		return fmt.Errorf("spec.enrolment.url is %q, but it has to look like https://<name or address>:<port>", raw)
	case u.Hostname() == "example.com" || strings.HasSuffix(u.Hostname(), ".example.com"):
		return fmt.Errorf("spec.enrolment.url is still %s. Set it to where your machines can reach Thyra", raw)
	}

	return nil
}

// checkServerCert refuses a private CA's server certificate that is not for the URL's
// host, so that no boot medium points at a Thyra that can't answer it. A missing
// certificate is left alone: Thyra may run elsewhere.
func checkServerCert(certFile, rawURL string) error {
	names, notAfter, err := keys.CertNames(certFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return err
	}

	u, _ := url.Parse(rawURL)
	if !slices.Contains(names, u.Hostname()) {
		return fmt.Errorf("%s is for %s, not %s. Run thyra ca %s to create a new one", certFile, strings.Join(names, ", "), u.Hostname(), u.Hostname())
	}

	if time.Until(notAfter) < 0 {
		return fmt.Errorf("%s expired on %s. Run thyra ca to create a new one", certFile, notAfter.Format(time.DateOnly))
	}

	return nil
}

// cmdCA makes this workspace's private CA (once) and a new server certificate for Thyra.
func cmdCA(fs *flag.FlagSet) run {
	keyType := fs.String("key-type", "", "the key type for a new CA, either ecdsa-p384 (default) or ecdsa-p256 (a CA that's already there keeps its own)")

	return func(_ context.Context, names []string) error {
		w, err := workspace.Find(".")
		if err != nil {
			return err
		}

		if len(names) == 0 {
			names = defaultCertNames(w.Context.Spec.Thyra.URL)
		}

		kt, err := keys.ParseKeyType(*keyType)
		if err != nil {
			return fmt.Errorf("--key-type: %w", err)
		}

		if have := keys.CAKeyType(w.File(workspace.CADir)); have != "" && *keyType != "" && have != kt {
			ui.Warn("Ignored --key-type, since the CA in .thyra/ca already has an %s key, and the boot media trust it", have)
		}

		if err := keys.PrivateCA(w.File(workspace.CADir), kt, names...); err != nil {
			return err
		}

		ui.Item(w.File(workspace.CADir)+"/", "ca.crt, and server.crt for "+strings.Join(names, ", ")+" (valid for 397 days, run thyra ca again to renew it)")
		ui.Warn("Make sure to back up ca.key, since the boot media only trust certificates signed by it")

		return nil
	}
}

// defaultCertNames are the names a certificate for Thyra at rawURL is for: its host,
// localhost and 127.0.0.1.
func defaultCertNames(rawURL string) []string {
	names := []string{}

	if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
		names = append(names, u.Hostname())
	}

	for _, n := range []string{"localhost", "127.0.0.1"} {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}

	return names
}

// localAddress is this machine's address on the network that leads to the internet: the
// address machines on the same network reach it at, as a guess for Thyra's URL. When
// that way out is a tunnel (a VPN), it is the address on a local network instead, as
// machines being set up are on the LAN, not on the VPN.
func localAddress() string {
	route := "127.0.0.1"

	if conn, err := net.Dial("udp", "192.0.2.1:9"); err == nil {
		route = conn.LocalAddr().(*net.UDPAddr).IP.String()
		conn.Close()
	}

	addrs := localAddresses()

	for _, a := range addrs {
		if a.ip == route && !a.tunnel {
			return route
		}
	}

	for _, a := range addrs {
		if !a.tunnel {
			return a.ip
		}
	}

	return route
}

// hostAddress is one of this machine's IPv4 addresses, and its interface.
type hostAddress struct {
	ip, iface string
	// tunnel: a VPN or other point-to-point link, which machines on the LAN don't reach.
	tunnel bool
}

// tunnelNames are the interface names of VPNs and overlay networks.
var tunnelNames = []string{"utun", "tun", "tap", "wg", "tailscale", "ppp", "ipsec", "zt", "gpd", "nordlynx"}

// virtualNames are the bridges of container and VM engines on this machine.
var virtualNames = []string{"docker", "br-", "veth", "virbr", "vmnet", "podman", "cni", "flannel", "cilium", "bridge", "vboxnet", "lima"}

// localAddresses are this machine's IPv4 addresses that other machines could reach it at:
// up, not loopback, not a container or VM bridge; tunnels marked.
func localAddresses() []hostAddress {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var out []hostAddress

	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 ||
			slices.ContainsFunc(virtualNames, func(p string) bool { return strings.HasPrefix(ifc.Name, p) }) {
			continue
		}

		tunnel := ifc.Flags&net.FlagPointToPoint != 0 ||
			slices.ContainsFunc(tunnelNames, func(p string) bool { return strings.HasPrefix(ifc.Name, p) })

		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.To4() == nil || ipn.IP.IsLinkLocalUnicast() {
				continue
			}

			out = append(out, hostAddress{ip: ipn.IP.String(), iface: ifc.Name, tunnel: tunnel})
		}
	}

	return out
}

// describeAddresses lists this machine's addresses for a person choosing one.
func describeAddresses() string {
	var parts []string

	for _, a := range localAddresses() {
		d := a.ip + " (" + a.iface
		if a.tunnel {
			d += ", which is a tunnel, e.g. a VPN, that machines on your LAN can't reach"
		}

		parts = append(parts, d+")")
	}

	return strings.Join(parts, ", ")
}

// runImager builds what with the Talos imager, under a spinner. On a terminal its output goes
// to a log in .thyra/build, shown in part if it fails; elsewhere to standard error.
func runImager(ctx context.Context, b *imager.Build, what string) (string, error) {
	if b.Binary == "" {
		if err := imager.Ready(ctx); err != nil {
			return "", err
		}
	}

	var logFile string

	if ui.Stderr.Live {
		logFile = b.Out + ".log"
		if err := os.MkdirAll(filepath.Dir(logFile), 0o700); err != nil {
			return "", err
		}

		f, err := os.Create(logFile)
		if err != nil {
			return "", err
		}
		defer f.Close()

		b.Output = f
	} else {
		b.Output = os.Stderr
	}

	s := ui.Begin("Building %s %s", what, ui.Style(ui.Dim, "(the first time it also pulls "+b.Image()+")"))

	file, err := b.Run(ctx)
	if err != nil {
		s.Fail("Couldn't build %s", what)

		if logFile != "" {
			if data, rerr := os.ReadFile(logFile); rerr == nil {
				lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
				for _, l := range lines[max(0, len(lines)-15):] {
					ui.Hint("%s", l)
				}
			}

			return "", fmt.Errorf("%w. The imager's log is in %s", err, logFile)
		}

		return "", err
	}

	s.Succeed("Built %s", what)

	if logFile != "" {
		os.Remove(logFile)
	}

	return file, nil
}
