package images

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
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
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/enrol"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// CmdNodeISO builds a machine's boot ISO, with its token.
func CmdNodeISO(fs *flag.FlagSet) cli.RunIn {
	out := fs.String("out", "", "where to write the ISO (default .thyra/iso/<name>-<version>.iso)")
	fresh := fs.Bool("new-token", false, "give the machine a new token first, so that older ISOs of it stop working")
	classes := fs.StringSlice("class", nil, "the type of a new machine, i.e. a folder in classes/, so that the ISO gets the extensions of that type (several with commas). One that's in machines/ already has its own")
	arch := fs.String("arch", "", "the machine's architecture, "+strings.Join(distro.Architectures(), " or ")+" (default: what its file in machines/ says, or else the cluster's)")

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) != 1 {
			return cli.Missing("the name of a machine", "thyra node iso <name> [--class <class>] [--arch <architecture>] [--out <file>] [--new-token]")
		}

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		if *arch == "" {
			*arch = machineArch(w, inv, pos[0])
		} else if err := distro.CheckArch(*arch); err != nil {
			return fmt.Errorf("--arch: %w", err)
		}

		of := *classes

		switch m, ok := inv.Machine(pos[0]); {
		case ok && len(of) > 0:
			return fmt.Errorf("%s is in %s already, with the classes it has there. Change those instead of using --class", pos[0], w.Path(render.MachinesFolder))
		case ok:
			of = m.Classes
		case pos[0] == workspace.SharedToken:
			shared, err := SharedClasses(w, inv, *arch)
			if err != nil {
				return err
			}

			of = slices.Concat(shared, of)
		}

		for _, c := range *classes {
			if err := CheckClass(w, c); err != nil {
				return err
			}
		}

		if *fresh {
			if err := newToken(w, inv, pos[0]); err != nil {
				return err
			}
		}

		if _, err := NewISO(w, inv, pos[0], *arch, of).Build(ctx, *out); err != nil {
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

// machineArch is the architecture of a machine, as far as we know: what its Machine says, also when it's on
// its way out of the cluster to be installed again, or else the Cluster's.
func machineArch(w *workspace.Workspace, inv *render.Inventory, name string) string {
	if m, ok := inv.Machine(name); ok {
		return m.Arch
	}

	if m, err := clusterdir.ReadMachine(w.File(workspace.WaitingDir, name, workspace.PreviousFile)); err == nil && m.Spec.Arch != "" {
		return m.Spec.Arch
	}

	return inv.Spec.OS.ArchOrDefault()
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
		if t, err := w.ReadSecret(filepath.Join(workspace.NodesDir, workspace.SharedToken+".token")); err == nil && workspace.SHA256(t) == m.TokenSHA256 {
			return fmt.Errorf("%s has the token of the ISO that the machines share. To replace that one, use thyra node iso %s --new-token", name, workspace.SharedToken)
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

		ui.OK("Put the new token's hash in %s. Commit it, since older ISOs work until then", w.Rel(f))
	}

	return nil
}

// ISO is the boot ISO of a machine, or the one that machines share (workspace.SharedToken).
type ISO struct {
	// Name is the machine's.
	Name string
	// Spec is the Cluster with the machine's architecture, and with the extensions that go on the ISO.
	Spec *v1alpha1.ClusterSpec

	w *workspace.Workspace
}

// NewISO is the ISO of a machine with these classes, whose extensions go on it. The ones that are only in
// its Machine don't, since it has started without them before.
func NewISO(w *workspace.Workspace, inv *render.Inventory, name, arch string, classes []string) *ISO {
	extensions := inv.Classes.Extensions(classes)
	if name == workspace.SharedToken { // the same ISO whatever order the machines come in
		slices.Sort(extensions)
	}

	return &ISO{Name: name, Spec: inv.Spec.WithArch(arch).WithExtensions(extensions), w: w}
}

// SharedClasses are the classes of the machines that started from the shared ISO of an architecture.
func SharedClasses(w *workspace.Workspace, inv *render.Inventory, arch string) ([]string, error) {
	token, err := w.ReadSecret(filepath.Join(workspace.NodesDir, workspace.SharedToken+".token"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	var out []string

	for _, m := range inv.Machines {
		if m.TokenSHA256 == workspace.SHA256(token) && m.Arch == arch {
			out = append(out, m.Classes...)
		}
	}

	return out, nil
}

// ISOName is what the ISO of a machine goes by. The machines only share one with those of the same
// architecture, so the shared one for another than amd64 has that in its name.
func ISOName(name, arch string) string {
	if name == workspace.SharedToken && arch != "amd64" {
		return name + "-" + arch
	}

	return name
}

// ISOPath is where an ISO goes by default, by its ISOName.
func ISOPath(w *workspace.Workspace, name, version string) string {
	return w.File(workspace.ISODir, name+"-"+version+".iso")
}

// Path is where the ISO goes by default, .thyra/iso/<name>-<version>.iso.
func (i *ISO) Path() string {
	return ISOPath(i.w, ISOName(i.Name, i.Spec.OS.ArchOrDefault()), i.Spec.OS.Version)
}

// whose is how we refer to it, as in node-1's boot ISO.
func (i *ISO) whose() string {
	if i.Name == workspace.SharedToken {
		return "the shared"
	}

	return i.Name + "'s"
}

// Build builds the ISO into out (default Path), with a fingerprint of its inputs beside it.
func (i *ISO) Build(ctx context.Context, out string) (string, error) {
	if err := CheckArch(ctx, &i.Spec.OS); err != nil {
		return "", err
	}

	b, err := i.prepare(ctx)
	if err != nil {
		return "", err
	}

	inputs := isoInputs(i.w, b)

	if err := i.addExtras(b); err != nil {
		return "", err
	}

	file, err := runImager(ctx, b, i.whose()+" boot ISO")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(b.Out)

	out = cmp.Or(out, i.Path())

	if err := os.MkdirAll(filepath.Dir(out), 0o700); err != nil {
		return "", err
	}

	if err := os.Rename(file, out); err != nil {
		return "", err
	}

	if err := os.WriteFile(out+InputsSuffix, []byte(inputs+"\n"), 0o600); err != nil {
		return "", err
	}

	i.say(out)

	return out, nil
}

// say says what you need to know about a new ISO.
func (i *ISO) say(out string) {
	ui.Item(out, "gets its config from "+i.Spec.Enrolment.URL)
	ui.Hint("It contains %s token, so make sure to keep it to yourself", i.whose())

	if wait, _ := i.waitForThyra(); wait != nil && *wait <= 0 {
		ui.Hint("A machine that starts from it waits for Thyra even if it's installed, also after a power cut or an upgrade")
	}

	if i.Spec.OS.SecureBoot {
		sid, _ := i.Spec.OS.SchematicID()
		ui.Hint("If the firmware is in setup mode, it also enrols your Secure Boot keys. The machines then install %s",
			render.InstallerImage(map[string]string{render.VarInstaller: i.Spec.OS.Installer, render.VarSchematicID: sid, render.VarVersion: i.Spec.OS.Version}))
	}
}

// InputsSuffix is for the file beside an ISO that says what it was built from.
const InputsSuffix = ".inputs"

// Inputs is a fingerprint of what Build would put in the ISO now.
func (i *ISO) Inputs(ctx context.Context) (string, error) {
	b, err := i.prepare(ctx)
	if err != nil {
		return "", err
	}

	return isoInputs(i.w, b), nil
}

// Current reports whether the ISO at Path was built from what Build would put in it now.
func (i *ISO) Current(ctx context.Context) (bool, error) {
	if !workspace.Exists(i.Path()) {
		return false, nil
	}

	want, err := i.Inputs(ctx)
	if err != nil {
		return false, err
	}

	have, err := os.ReadFile(i.Path() + InputsSuffix)

	return err == nil && strings.TrimSpace(string(have)) == want, nil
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

// kernelArg has the machine start with a kernel argument.
func kernelArg(b *imager.Build, arg string) { b.Args = append(b.Args, "--extra-kernel-arg", arg) }

// prepare is the build with what the machine can't do without: Talos with the schematic's extensions and
// kernel arguments, and a talos.config URL that asks Thyra for its config with the machine's token. The
// imager runs here, so the token is never sent anywhere.
func (i *ISO) prepare(ctx context.Context) (*imager.Build, error) {
	if err := checkEnrolURL(i.Spec.Enrolment.URL); err != nil {
		return nil, err
	}

	args, err := imager.SchematicArgs(ctx, i.Spec.OS.ExtensionsVersionOrDefault(), &i.Spec.OS.Schematic)
	if err != nil {
		return nil, err
	}

	b := &imager.Build{
		Distribution: i.Spec.OS.Distribution, TalosVersion: i.Spec.OS.Version, Arch: i.Spec.OS.ArchOrDefault(), Kind: imager.ISO,
		Out: i.w.File(workspace.BuildDir, "iso-"+i.Name), SecureBootDir: i.w.File(workspace.SecureBootDir), Args: args,
	}

	if err := i.trustCA(b); err != nil {
		return nil, err
	}

	if err := i.secureBoot(b); err != nil {
		return nil, err
	}

	token, err := i.w.NodeToken(i.Name)
	if err != nil {
		return nil, err
	}

	// A machine without a serial number (most VMs) waits 90 seconds for one before each
	// ask, so the serial can be left out. It is only shown, for a human to compare.
	serial := "&serial=${serial}"
	if !i.Spec.Enrolment.SerialOrDefault() {
		serial = ""
	}

	kernelArg(b, "talos.config="+strings.TrimRight(i.Spec.Enrolment.URL, "/")+"/v1/config?uuid=${uuid}"+serial+"&mac=${mac}&token="+token)

	return b, nil
}

// trustCA has Talos trust a private CA before it fetches its config. The machine trusts that CA alone, so
// Thyra's certificate has to come from it.
func (i *ISO) trustCA(b *imager.Build) error {
	ca, pem, err := i.enrolCA()
	if ca == "" || err != nil {
		return err
	}

	served := i.w.File(workspace.CADir, keys.ServerCert)
	if err := keys.CheckServerCert(served, i.Spec.Enrolment.URL); err != nil {
		return err
	}

	if err := keys.CheckSignedBy(served, pem); err != nil {
		return fmt.Errorf("Thyra's certificate %s doesn't come from %s, the CA that the boot medium trusts: %w", served, ca, err)
	}

	early, err := keys.TrustEarly(pem)
	if err != nil {
		return err
	}

	kernelArg(b, "talos.config.early="+early)

	return nil
}

// secureBoot makes it a UKI signed with our keys, if the Cluster has Secure Boot. Its kernel command line,
// token included, is part of what is signed, and the ISO enrols our keys while the firmware is in setup mode.
func (i *ISO) secureBoot(b *imager.Build) error {
	if !i.Spec.OS.SecureBoot {
		return nil
	}

	if i.Spec.OS.Installer == "" || strings.HasPrefix(i.Spec.OS.Installer, "factory.talos.dev/") {
		return errors.New("Secure Boot needs an installer signed with your keys. Set spec.os.installer to a repository for it, and build it with thyra os installer")
	}

	b.Kind = imager.SecureBootISO
	b.Args = append(b.Args, "--secureboot-enroll-keys", cmp.Or(os.Getenv("SECUREBOOT_ENROLL_KEYS"), "force"))

	if os.Getenv("SECUREBOOT_MS_CERTS") == "true" {
		b.Args = append(b.Args, "--secureboot-include-well-known-certs")
	}

	return nil
}

// addExtras adds what a machine can do without. None of it counts as an input, since an ISO from before may
// be on a boot medium already, and works too.
func (i *ISO) addExtras(b *imager.Build) error {
	sink, err := enrol.ReportsTo(i.Spec.Enrolment.URL)
	if err != nil {
		return err
	}

	kernelArg(b, "talos.events.sink="+sink)
	kernelArg(b, "talos.hostname="+mediumHostname(i.Name))

	return i.addChooser(b)
}

// addChooser has an ISO ask Thyra what to do with a machine that Talos is installed on, and start its
// disk if there's no answer (bootmedium).
func (i *ISO) addChooser(b *imager.Build) error {
	if err := bootmedium.Ready(b.Arch); err != nil {
		ui.Warn("If the machine starts from this ISO once it's installed, it stops there, since %v", err)

		return nil
	}

	token, err := i.w.NodeToken(i.Name)
	if err != nil {
		return err
	}

	_, ca, err := i.enrolCA()
	if err != nil {
		return err
	}

	conf := &protocol.Config{
		URL: i.Spec.Enrolment.URL, Token: token, CA: string(ca), RestartAfter: int(i.Spec.Enrolment.RestartAfterOrDefault().Seconds()),
	}

	wait, err := i.waitForThyra()
	if err != nil {
		return err
	}

	if wait != nil {
		seconds := int(math.Ceil(time.Duration(*wait).Seconds())) // 0 is forever
		conf.Wait = &seconds
	}

	kernelArg(b, bootmedium.KernelArg)
	b.Extra, err = bootmedium.Initramfs(b.Arch, conf)

	return err
}

// waitForThyra is how long a machine that's installed waits for us on its boot medium: what its Machine
// says, else what the Cluster does. It's nil if neither says.
func (i *ISO) waitForThyra() (*v1alpha1.Duration, error) {
	inv, err := render.LoadMachines(i.w.ClusterDir())
	if err != nil {
		return nil, err
	}

	for _, m := range inv.Machines {
		if m.Name == i.Name && m.WaitForThyra != nil {
			return m.WaitForThyra, nil
		}
	}

	// On its way out of the cluster, to be installed again.
	if m, err := clusterdir.ReadMachine(i.w.File(workspace.WaitingDir, i.Name, workspace.PreviousFile)); err == nil && m.Spec.WaitForThyra != nil {
		return m.Spec.WaitForThyra, nil
	}

	return i.Spec.Enrolment.WaitForThyra, nil
}

// enrolCA is the CA that the boot medium trusts, and the file that it's in: the Cluster's enrolment.caFile,
// else this workspace's private CA, else none.
func (i *ISO) enrolCA() (file string, pem []byte, err error) {
	switch named := i.Spec.Enrolment.CAFile; {
	case filepath.IsAbs(named):
		file = named
	case named != "":
		file = i.w.ClusterDir(named)
	case i.w.Has(workspace.CADir, keys.CACert):
		file = i.w.File(workspace.CADir, keys.CACert)
	default:
		return "", nil, nil
	}

	if pem, err = os.ReadFile(file); err != nil {
		return "", nil, fmt.Errorf("couldn't read the CA that the boot media trusts: %w", err)
	}

	return file, pem, nil
}

// mediumHostname is what a machine is called while it runs from its boot medium, so that its screen and
// the network say which one it is, and that it isn't the installed one.
func mediumHostname(name string) string {
	const suffix = "-boot-iso"

	if name == workspace.SharedToken {
		name = "thyra"
	}

	return strings.TrimRight(name[:min(len(name), 63-len(suffix))], "-") + suffix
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
