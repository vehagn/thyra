package main

import (
	"os"
	"path/filepath"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// With --advanced, init also asks what it otherwise writes with defaults. Each question
// keeps quiet when its flag was given, and the default is what init writes without it.

// askAdvancedVersions asks for the versions and the architecture, right after the
// distribution: what follows (post-quantum, the installer) depends on them.
func askAdvancedVersions(p *prompter, o *bootstrapOptions) error {
	if !o.advanced || !p.interactive() {
		return nil
	}

	hintf("These are the advanced questions. Press Enter to use the value in brackets")

	var err error

	d := distro.MustGet(o.distribution)

	if !o.set["talos-version"] {
		if o.talosVersion, err = p.askValid("Which "+d.Title+" version?", o.talosVersion, checkVersion); err != nil {
			return err
		}

		o.talosVersion = withV(o.talosVersion)
	}

	if o.distribution == distro.HeimdallOS && !o.set["extensions-version"] {
		hintf("System extensions come from the siderolabs/extensions release that fits its kernel")

		if o.extensions, err = p.askValid("Which siderolabs/extensions release?", o.extensions, checkVersion); err != nil {
			return err
		}

		o.extensions = withV(o.extensions)
	}

	if !o.set["kubernetes-version"] {
		if o.kubeVersion, err = p.askValid("Which Kubernetes version? (For new machines)", withV(o.kubeVersion), checkVersion); err != nil {
			return err
		}

		o.kubeVersion = withV(o.kubeVersion)
	}

	if !o.set["arch"] {
		arm := "arm64 machines"
		if o.distribution == distro.HeimdallOS {
			arm += " (HeimdallOS only has amd64 so far)"
		}

		if o.arch, err = p.choose("Which architecture?", []choice{
			{"amd64", "x86-64 machines"},
			{"arm64", arm},
		}, o.arch); err != nil {
			return err
		}
	}

	return nil
}

// askAdvancedMachines asks for what every machine's config gets: NTP servers, the
// install disk, whether control planes run workloads, and the private CA's key type.
func askAdvancedMachines(p *prompter, w *workspace.Workspace, o *bootstrapOptions) error {
	if !o.advanced || !p.interactive() {
		return nil
	}

	var err error

	if !o.set["ntp"] {
		if o.ntp, err = p.askValid("Which NTP servers? (Comma-separated. One on your own network is best)", o.ntp, checkNTP); err != nil {
			return err
		}
	}

	if !o.set["install-disk"] {
		how, err := p.choose("How should the install disk be chosen?", []choice{
			{"pick", "you pick it from each machine's own list during the bootstrap. If there's only one NVMe disk, we use that without asking"},
			{"selector", "by a Talos disk selector that you write now"},
		}, "pick")
		if err != nil {
			return err
		}

		if how == "selector" {
			hintf("The disk it matches will be wiped, so make sure it doesn't match the boot medium or a data disk")
			hintf(`E.g. disk.transport == "nvme" && disk.size < 300u * GB. You can list a machine's disks with %s`,
				code("thyra hardware report"))

			if o.installDisk, err = p.askValid("Which disk selector?", o.installDisk, checkDiskSelector); err != nil {
				return err
			}
		}
	}

	if !o.set["control-plane-workloads"] {
		if o.cpWorkloads, err = p.yesNo("Let control planes run ordinary pods too? (Good for a small cluster)", o.cpWorkloads); err != nil {
			return err
		}
	}

	if !o.set["key-type"] && !w.Has(workspace.CADir) {
		def := string(keys.DefaultKeyType)
		if o.keyType != "" {
			def = o.keyType
		}

		if o.keyType, err = p.choose("Which key type for the private CA? (It signs Thyra's and zot's certificates)", []choice{
			{string(keys.ECDSAP384), "ECDSA P-384, as Talos uses"},
			{string(keys.ECDSAP256), "ECDSA P-256, for clients that don't support P-384"},
		}, def); err != nil {
			return err
		}
	}

	return nil
}

// afterBoot are what thyra init --advanced only asks whether you want. The rest depends on a
// machine's hardware, so bootstrap asks it. Until then the file is there with only a comment.
var afterBoot = []struct{ file, about, question string }{
	{networksFile, "the networks", "Set up VLANs, bridges for VMs, or a storage network?"},
	{volumesFile, "the partitions", "Set up partitions for your own data?"},
}

// settled reports whether a file in the cluster's folder is there, with more than that comment.
func settled(w *workspace.Workspace, file string) bool {
	data, err := os.ReadFile(filepath.Join(w.ClusterDir(), file))

	return err == nil && !render.OnlyComments(data)
}

// askForLater asks whether you want those, with the default no.
func askForLater(p *prompter, w *workspace.Workspace, o *bootstrapOptions) error {
	titled := !p.interactive() // nothing is asked then

	for _, x := range afterBoot {
		if !o.advanced || settled(w, x.file) {
			continue
		}

		if !titled {
			section("Networks and partitions")

			titled = true
		}

		want, err := p.yesNo(x.question+" (We go through the details during the bootstrap)", false)
		if err != nil {
			return err
		}

		if !want {
			continue
		}

		item(filepath.Join(w.Path(), x.file), "we fill this in during the bootstrap")

		if err := os.WriteFile(filepath.Join(w.ClusterDir(), x.file),
			[]byte("# thyra bootstrap asks about "+x.about+" once the first machine has booted, and writes them here.\n"), 0o644); err != nil {
			return err
		}
	}

	return nil
}
