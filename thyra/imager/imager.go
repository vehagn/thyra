// Package imager builds Talos boot media and installer images on this machine with the
// imager of the Talos distribution (Talos Linux or HeimdallOS), run in a container (podman or docker), and pushes installer images.
//
// The imager builds from its own kernel and initramfs: whatever the Cluster's schematic
// adds (official extensions, extra kernel arguments) is passed to it as arguments, so a
// boot medium carries the same as the installer the machines go on to install. Nothing is
// sent to an Image Factory: an ISO holds a machine's enrolment token.
package imager

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/klauspost/compress/zstd"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/schematic"
)

// Kinds of output.
const (
	ISO                 = "iso"
	SecureBootISO       = "secureboot-iso"
	Installer           = "installer"
	SecureBootInstaller = "secureboot-installer"
)

// SecureBootMount is where the imager looks for the Secure Boot keys.
const SecureBootMount = "/secureboot"

// SecureBootFiles are the keys that it reads there.
var SecureBootFiles = []string{"uki-signing-key.pem", "uki-signing-cert.pem", "pcr-signing-key.pem"}

// Engine is the container engine to run the imager with: CONTAINER_CLI, else podman,
// else docker.
func Engine() (string, error) {
	if e := os.Getenv("CONTAINER_CLI"); e != "" {
		if _, err := exec.LookPath(e); err != nil {
			return "", fmt.Errorf("CONTAINER_CLI is set to %s, which isn't installed", e)
		}

		return e, nil
	}

	for _, e := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(e); err == nil {
			return e, nil
		}
	}

	return "", errors.New("we need either podman or docker to run the Talos imager, and couldn't find any of them. Install one " +
		"(on macOS: brew install podman && podman machine init --rootful && podman machine start), " +
		"or set CONTAINER_CLI if you have another one")
}

// Ready checks that the container engine runs. podman on macOS and docker need more than being
// installed.
func Ready(ctx context.Context) error {
	e, err := Engine()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, e, "info").CombinedOutput()
	if err == nil && !bytes.Contains(out, []byte("Cannot connect to the Docker daemon")) {
		return nil
	}

	start := "start it"
	switch {
	case filepath.Base(e) == "podman" && runtime.GOOS == "darwin":
		start = "start it with podman machine start"
	case filepath.Base(e) == "docker" && runtime.GOOS == "darwin":
		start = "start Docker Desktop"
	case filepath.Base(e) == "docker":
		start = "start it, e.g. with sudo systemctl start docker, and make sure that you may use it"
	}

	return fmt.Errorf("we need %s to build the boot ISOs, but it doesn't answer. Please %s", e, start)
}

// Build is one run of the imager.
type Build struct {
	// Engine runs the container; empty: Engine().
	Engine string
	// Binary is an imager to run as it is, inside its own container image, rather than in a
	// container of its own. It reads the Secure Boot keys from SecureBootMount.
	Binary string
	// Distribution and TalosVersion pick the imager, e.g. ghcr.io/siderolabs/imager:<version>.
	// An empty Distribution is Talos.
	Distribution string
	TalosVersion string
	Arch         string
	// Kind is ISO, SecureBootISO, Installer or SecureBootInstaller.
	Kind string
	// Out is the folder the imager writes to; it is emptied first.
	Out string
	// SecureBootDir holds SecureBootFiles: the secureboot kinds need it.
	SecureBootDir string
	// Extra is an archive (cpio) for the kernel to unpack after Talos's own initramfs.
	Extra []byte
	// Args go to the imager after the kind and --arch.
	Args []string
	// Output gets the imager's output; nil: discarded.
	Output io.Writer
}

// Image is the imager's container image.
func (b *Build) Image() string { return distro.MustGet(b.Distribution).Imager(b.TalosVersion) }

// File is the name of what the imager writes for the kind.
func (b *Build) File() string {
	switch b.Kind {
	case SecureBootISO:
		return "metal-" + b.Arch + "-secureboot.iso"
	case Installer:
		return "installer-" + b.Arch + ".tar"
	case SecureBootInstaller:
		return "installer-" + b.Arch + "-secureboot.tar"
	default:
		return "metal-" + b.Arch + ".iso"
	}
}

// SecureBoot reports whether the kind is signed with our keys.
func (b *Build) SecureBoot() bool { return strings.HasPrefix(b.Kind, "secureboot-") }

// Run runs the imager and returns the path of what it made.
func (b *Build) Run(ctx context.Context) (string, error) {
	out, err := filepath.Abs(b.Out)
	if err != nil {
		return "", err
	}

	if err := os.RemoveAll(out); err != nil {
		return "", err
	}

	if err := os.MkdirAll(out, 0o700); err != nil {
		return "", err
	}

	keys := ""

	if b.SecureBoot() {
		if b.SecureBootDir == "" {
			return "", errors.New("we need the signing keys to build an image for Secure Boot. You can create them with thyra talos keys")
		}

		if keys, err = filepath.Abs(b.SecureBootDir); err != nil {
			return "", err
		}

		for _, f := range SecureBootFiles {
			if _, err := os.Stat(filepath.Join(keys, f)); err != nil {
				return "", fmt.Errorf("couldn't read the Secure Boot keys, which you can create with thyra talos keys: %w", err)
			}
		}
	}

	command, err := b.command(out, keys)
	if err != nil {
		return "", err
	}

	if b.Extra != nil {
		initramfs, err := b.initramfs(ctx, command[0], out)
		if err != nil {
			return "", err
		}
		defer os.Remove(initramfs)

		i := slices.Index(command, b.Image())
		command = slices.Insert(command, i, "-v", initramfs+":"+b.initramfsPath()+":ro")
	}

	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = b.Output, b.Output

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("the Talos imager failed (%s %s, %w)", command[0], b.Image(), err)
	}

	file := filepath.Join(out, b.File())
	if _, err := os.Stat(file); err != nil {
		return "", fmt.Errorf("the Talos imager didn't write %s: %w", b.File(), err)
	}

	return file, nil
}

func (b *Build) initramfsPath() string { return "/usr/install/" + b.Arch + "/initramfs.xz" }

// initramfs is the imager's own initramfs with Extra after it, in the folder out. The imager reads the first
// archive in it for its kernel modules, so Extra can't come before that, and has to be compressed as well.
func (b *Build) initramfs(ctx context.Context, engine, out string) (string, error) {
	run := func(args ...string) (string, error) {
		var stderr bytes.Buffer

		cmd := exec.CommandContext(ctx, engine, args...)
		cmd.Stderr = &stderr

		stdout, err := cmd.Output()
		if err != nil {
			err = fmt.Errorf("couldn't take the initramfs out of %s: %w: %s", b.Image(), err, bytes.TrimSpace(stderr.Bytes()))
		}

		return strings.TrimSpace(string(stdout)), err
	}

	id, err := run("create", b.Image())
	if err != nil {
		return "", err
	}
	defer func() { _, _ = run("rm", id) }()

	talos := filepath.Join(out, "talos-initramfs.xz")
	defer os.Remove(talos)

	if _, err := run("cp", id+":"+b.initramfsPath(), talos); err != nil {
		return "", err
	}

	in, err := os.Open(talos)
	if err != nil {
		return "", err
	}
	defer in.Close()

	// It has a token in it, and the imager runs as root.
	to, err := os.OpenFile(filepath.Join(out, "initramfs.xz"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	defer to.Close()

	magic := make([]byte, 4)
	if _, err := io.ReadFull(in, magic); err != nil || !bytes.Equal(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		return "", fmt.Errorf("the initramfs in %s isn't compressed with zstd", b.Image())
	}

	if _, err := io.Copy(to, io.MultiReader(bytes.NewReader(magic), in)); err != nil {
		return "", err
	}

	z, err := zstd.NewWriter(to)
	if err != nil {
		return "", err
	}

	if _, err := z.Write(b.Extra); err != nil {
		return "", err
	}

	if err := z.Close(); err != nil {
		return "", err
	}

	return to.Name(), to.Close()
}

// command is what runs the imager: a container, or Binary. out and keys are the folders that it
// writes to and reads the Secure Boot keys from. Without Secure Boot, keys is empty.
func (b *Build) command(out, keys string) ([]string, error) {
	args := append([]string{b.Kind, "--arch", b.Arch}, b.Args...)

	if b.Binary != "" {
		// Its image says which version it builds, whatever we tag the result with.
		if v := os.Getenv("VERSION"); v != "" && v != b.TalosVersion {
			return nil, fmt.Errorf("this is the imager for Talos %s, and we need the one for %s (%s)", v, b.TalosVersion, b.Image())
		}

		return append([]string{b.Binary}, append(args, "--output", out)...), nil
	}

	engine := b.Engine
	if engine == "" {
		var err error
		if engine, err = Engine(); err != nil {
			return nil, err
		}
	}

	run := []string{engine, "run", "--rm", "--privileged", "-v", out + ":/out"}
	if keys != "" {
		run = append(run, "-v", keys+":"+SecureBootMount+":ro")
	}

	return append(append(run, b.Image()), args...), nil
}

// SchematicArgs are the imager arguments that stand for a schematic: every official
// extension, pinned by digest from the catalog of a siderolabs/extensions release (for
// Talos, its own version), and the extra kernel arguments.
func SchematicArgs(ctx context.Context, extensionsVersion string, s *schematic.Schematic) ([]string, error) {
	var args []string

	if exts := s.Customization.SystemExtensions.OfficialExtensions; len(exts) > 0 {
		refs, err := ExtensionImages(ctx, extensionsVersion, exts)
		if err != nil {
			return nil, err
		}

		for _, ref := range refs {
			args = append(args, "--system-extension-image", ref)
		}
	}

	for _, karg := range s.Customization.ExtraKernelArgs {
		args = append(args, "--extra-kernel-arg", karg)
	}

	return args, nil
}

// ExtensionImages looks the named official extensions (siderolabs/i915, say) up in the
// catalog of a siderolabs/extensions release and returns their image references, pinned.
func ExtensionImages(ctx context.Context, extensionsVersion string, names []string) ([]string, error) {
	catalog, err := extensionCatalog(ctx, extensionsVersion)
	if err != nil {
		return nil, err
	}

	refs := make([]string, 0, len(names))

	for _, n := range names {
		ref, ok := catalog["ghcr.io/"+n]
		if !ok {
			return nil, fmt.Errorf("there's no extension %s in siderolabs/extensions %s", n, extensionsVersion)
		}

		refs = append(refs, ref)
	}

	return refs, nil
}

// ExtensionNames are the official extensions of a siderolabs/extensions release, as the
// schematic names them (siderolabs/i915), sorted.
func ExtensionNames(ctx context.Context, extensionsVersion string) ([]string, error) {
	catalog, err := extensionCatalog(ctx, extensionsVersion)
	if err != nil {
		return nil, err
	}

	out := make([]string, 0, len(catalog))

	for repo := range catalog {
		if name, ok := strings.CutPrefix(repo, "ghcr.io/"); ok {
			out = append(out, name)
		}
	}

	slices.Sort(out)

	return out, nil
}

// extensionCatalog reads image-digests from ghcr.io/siderolabs/extensions:<version>: one
// pinned reference a line, repository:tag@digest. The map is repository → reference.
func extensionCatalog(ctx context.Context, version string) (map[string]string, error) {
	image := "ghcr.io/siderolabs/extensions:" + version

	img, err := crane.Pull(image, crane.WithContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("the extensions catalog %s: %w", image, err)
	}

	pr, pw := io.Pipe()
	exported := make(chan error, 1)

	go func() {
		err := crane.Export(img, pw)
		exported <- err
		pw.CloseWithError(err)
	}()
	defer pr.Close()

	tr := tar.NewReader(pr)

	for {
		h, err := tr.Next()
		if err != nil {
			pr.Close()

			if xerr := <-exported; xerr != nil {
				err = xerr
			}

			return nil, fmt.Errorf("the extensions catalog %s: no image-digests: %w", image, err)
		}

		if strings.TrimPrefix(h.Name, "./") != "image-digests" {
			continue
		}

		catalog := map[string]string{}
		sc := bufio.NewScanner(tr)

		for sc.Scan() {
			ref := strings.TrimSpace(sc.Text())
			repo, _, ok := strings.Cut(ref, ":")
			if ok {
				catalog[repo] = ref
			}
		}

		return catalog, sc.Err()
	}
}

// Push pushes an image tarball the imager wrote (an installer) to ref and returns its
// digest.
func Push(ctx context.Context, tarball, ref string, extra ...crane.Option) (string, error) {
	img, err := crane.Load(tarball)
	if err != nil {
		return "", err
	}

	opts := registryOptions(ctx, extra)

	if err := crane.Push(img, ref, opts...); err != nil {
		return "", explain(ref, err)
	}

	return crane.Digest(ref, opts...)
}

// Exists reports whether ref is in its registry. An error means the registry could not
// be asked.
func Exists(ctx context.Context, ref string, extra ...crane.Option) (bool, error) {
	if _, err := name.ParseReference(ref); err != nil {
		return false, err
	}

	_, err := crane.Head(ref, registryOptions(ctx, extra)...)
	if err == nil {
		return true, nil
	}

	var terr *transport.Error
	if errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound {
		return false, nil
	}

	return false, explain(ref, err)
}

// ErrNotAllowed is a registry's no to a push.
var ErrNotAllowed = errors.New("you're either not logged in, or not allowed to push there")

// CanPush checks that this machine may push to repo, with the credentials docker login
// or podman login keep, or the ones extra gives. An error says why not.
func CanPush(ctx context.Context, repo string, extra ...crane.Option) error {
	o := crane.GetOptions(registryOptions(ctx, extra)...)

	ref, err := name.ParseReference(repo+":thyra-push-check", o.Name...)
	if err != nil {
		return err
	}

	t := o.Transport
	if tr, ok := t.(*http.Transport); ok {
		t = tr.Clone()
	}

	err = remote.CheckPushPermission(ref, o.Keychain, t)

	var terr *transport.Error
	if errors.As(err, &terr) && (terr.StatusCode == http.StatusUnauthorized || terr.StatusCode == http.StatusForbidden) {
		return ErrNotAllowed
	}

	return explain(repo, err)
}

// FlashScript writes an image to a removable boot medium and reads it back, with checks
// against writing to the wrong disk; thyra node flash runs it with bash.
//
//go:embed flash.sh
var FlashScript string
