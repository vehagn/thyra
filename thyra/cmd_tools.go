package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/schematic"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The Image Factory, for thyra talos schematic --register.
const defaultFactory = "https://factory.talos.dev"

// signalContext ends on the first Ctrl-C (or SIGTERM), so a command can stop what it is
// doing and clean up; a second one ends the process at once, as if nothing caught it.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-ctx.Done()
		stop()
	}()

	return ctx, stop
}

// needWorkspace is the workspace the current folder is in, or an error that says how to
// make one.
func needWorkspace() (*workspace.Workspace, error) {
	w, err := findWorkspace()
	if errors.Is(err, workspace.ErrNotFound) {
		return nil, errors.New("this isn't a cluster repository, since there's no .thyra/ here. Go to yours, or start one with thyra init")
	}

	return w, err
}

// cmdTalosKeys makes the Secure Boot signing keys, once.
func cmdTalosKeys(args []string) error {
	fs := flag.NewFlagSet("talos keys", flag.ContinueOnError)
	cn := fs.String("common-name", "Talos Secure Boot", "the signing certificate's common name")
	out := fs.String("out", "", "folder for the keys (default: .thyra/secureboot)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if *out == "" {
		w, err := needWorkspace()
		if err != nil {
			return err
		}

		*out = w.File(workspace.SecureBootDir)
	}

	if err := keys.SecureBootKeys(*out, *cn); err != nil {
		return err
	}

	item(*out+"/", "uki-signing-key.pem, uki-signing-cert.pem, pcr-signing-key.pem")
	warnf("Make a backup of them. A machine with these keys in its firmware boots nothing else, and only they open a disk that's sealed with its TPM")

	return nil
}

// cmdSchematic prints the Cluster's schematic, its ID, or registers it with the Image
// Factory so that the Factory serves its installer.
func cmdSchematic(args []string) error {
	fs := flag.NewFlagSet("talos schematic", flag.ContinueOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml (THYRA_DIR, else THYRA_PATH; in a workspace, its own)")
	id := fs.Bool("id", false, "print the schematic's ID")
	register := fs.Bool("register", false, "register it with the Image Factory (--factory), so that it builds the installer")
	factory := fs.String("factory", env("TALOS_FACTORY_URL", defaultFactory), "the Image Factory (TALOS_FACTORY_URL)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	inv, err := render.LoadInventory(*dir)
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
			return fmt.Errorf("%s has no Image Factory. Its machines install from spec.talos.installer, "+
				"which you can build with thyra talos installer. If you run a Factory yourself, name it with --factory", d.Title)
		}

		ctx, stop := signalContext()
		defer stop()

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
func cmdInstaller(args []string) error {
	fs := flag.NewFlagSet("talos installer", flag.ContinueOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml")
	pushTo := fs.String("push-to", env("TALOS_REGISTRY", ""), "repository to push to, when you reach it at another name than the machines do (TALOS_REGISTRY; default spec.talos.installer)")
	missing := fs.Bool("missing", false, "build only the installers the registry doesn't have yet")
	machine := fs.String("machine", "", "build only this machine's installer (default: the cluster's and every machine's own)")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(*dir)
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	return ensureInstallers(ctx, w, inv, installerOptions{pushTo: *pushTo, rebuild: !*missing, only: *machine})
}

// cmdNodeToken prints the sha256 of a machine's enrolment token, for its Machine.
func cmdNodeToken(args []string) error {
	fs := flag.NewFlagSet("node token", flag.ContinueOnError)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return whichMachine("thyra node token <name>")
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	token, err := w.NodeToken(pos[0])
	if err != nil {
		return err
	}

	fmt.Printf("tokenSha256 for %s: %s\n", pos[0], workspace.SHA256(token))

	return nil
}

// cmdNodeISO builds a machine's boot ISO, with its token.
func cmdNodeISO(args []string) error {
	fs := flag.NewFlagSet("node iso", flag.ContinueOnError)
	dir := fs.String("dir", clusterDir(), "the folder with cluster.yaml")
	out := fs.String("out", "", "where to write the ISO (default .thyra/iso/<name>-<version>.iso)")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return missing("the name of a machine", "thyra node iso <name> [--out <file>]")
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	inv, err := render.LoadInventory(*dir)
	if err != nil {
		return err
	}

	ctx, stop := signalContext()
	defer stop()

	_, err = buildISO(ctx, w, &inv.Spec, *dir, pos[0], *out)

	return err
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
			return nil, fmt.Errorf("couldn't read the CA that the boot media trust: %w", err)
		}

		served := orDefault(os.Getenv("THYRA_TLS_CERT"), filepath.Join(filepath.Dir(ca), "server.crt"))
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
			return nil, errors.New("Secure Boot needs an installer signed with your keys. Set spec.talos.installer to the repository for it, and build it with thyra talos installer")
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
		hintf("We can't check %s, since it's from an older Thyra. Delete it if", filepath.Base(path))
		hintf("Thyra's URL, the CA, the token, or the keys have changed since")

		return true, nil
	}

	return err == nil && strings.TrimSpace(string(have)) == isoInputs(w, b), nil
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

	sink, err := reportsTo(enrolURL)
	if err != nil {
		return "", err
	}

	b.Args = append(b.Args, "--extra-kernel-arg", "talos.events.sink="+sink)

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
	item(out, "gets its config from "+enrolURL)
	hintf("It contains %s token, so keep it to yourself", whose)

	if spec.Talos.SecureBoot {
		sid, _ := spec.Talos.SchematicID()
		hintf("It enrols your Secure Boot keys if the firmware is in setup mode. The machines install %s",
			render.InstallerImage(map[string]string{"TALOS_INSTALLER": spec.Talos.Installer, "SCHEMATIC_ID": sid, "TALOS_VERSION": spec.Talos.Version}))
	}

	return out, nil
}

// enrolCA is the CA file boot media trust: the Cluster's enrolment.caFile, else this
// workspace's private CA (THYRA_CA_CERT, or .thyra/ca), else none.
func enrolCA(w *workspace.Workspace, spec *v1alpha1.ClusterSpec, dir string) string {
	if f := spec.Enrolment.CAFile; f != "" {
		if filepath.IsAbs(f) {
			return f
		}

		return filepath.Join(dir, f)
	}

	if os.Getenv("THYRA_TLS") == "files" {
		if ca := os.Getenv("THYRA_CA_CERT"); ca != "" {
			return ca
		}

		// The CA made in this run, after the environment was read from .thyra.
		if w != nil && w.Has(workspace.CADir, keys.CACert) {
			return w.File(workspace.CADir, keys.CACert)
		}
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
		return fmt.Errorf("spec.enrolment.url is %q, and has to be https://<name or address>:<port>", raw)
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
		return fmt.Errorf("%s is for %s, not %s. Run thyra ca %s to make a new one", certFile, strings.Join(names, ", "), u.Hostname(), u.Hostname())
	}

	if time.Until(notAfter) < 0 {
		return fmt.Errorf("%s expired on %s. Run thyra ca to make a new one", certFile, notAfter.Format(time.DateOnly))
	}

	return nil
}

// cmdCA makes this workspace's private CA (once) and a new server certificate for Thyra.
func cmdCA(args []string) error {
	fs := flag.NewFlagSet("ca", flag.ContinueOnError)
	keyType := fs.String("key-type", "", "the key type for a new CA, either ecdsa-p384 (default) or ecdsa-p256 (a CA that's already there keeps its own)")

	names, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	w, err := needWorkspace()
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
		warnf("Ignored --key-type: the CA in .thyra/ca already has an %s key, and the boot media trust it", have)
	}

	if err := keys.PrivateCA(w.File(workspace.CADir), kt, names...); err != nil {
		return err
	}

	if w.Context.Spec.Thyra.TLS == "" {
		w.Context.Spec.Thyra.TLS = v1alpha1.TLSPrivateCA
		if err := w.Save(); err != nil {
			return err
		}
	}

	item(w.File(workspace.CADir)+"/", "ca.crt, and server.crt for "+strings.Join(names, ", ")+" (valid for 397 days, run thyra ca again to renew it)")
	warnf("Make a backup of ca.key, since the boot media trust what it signs")

	if w.Context.Spec.Thyra.TLS != v1alpha1.TLSPrivateCA {
		infof("Thyra uses %s certificates here. To use this one, set spec.thyra.tls to private-ca in %s",
			w.Context.Spec.Thyra.TLS, w.File(workspace.ContextFile))
	}

	return nil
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
			d += ", a tunnel such as a VPN, which machines on the LAN can't reach"
		}

		parts = append(parts, d+")")
	}

	return strings.Join(parts, ", ")
}

// runImager builds what with the Talos imager, under a spinner. On a terminal its output goes
// to a log in .thyra/build, shown in part if it fails; elsewhere to standard error.
func runImager(ctx context.Context, b *imager.Build, what string) (string, error) {
	if err := imager.Ready(ctx); err != nil {
		return "", err
	}

	var logFile string

	if ui.live {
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

	s := begin("Building %s %s", what, ui.style(styleDim, "(the first time it also pulls "+b.Image()+")"))

	file, err := b.Run(ctx)
	if err != nil {
		s.fail("Couldn't build %s", what)

		if logFile != "" {
			if data, rerr := os.ReadFile(logFile); rerr == nil {
				lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
				for _, l := range lines[max(0, len(lines)-15):] {
					hintf("%s", l)
				}
			}

			return "", fmt.Errorf("%w. The imager's log is in %s", err, logFile)
		}

		return "", err
	}

	s.succeed("Built %s", what)

	if logFile != "" {
		os.Remove(logFile)
	}

	return file, nil
}
