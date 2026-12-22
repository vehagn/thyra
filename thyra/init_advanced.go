package main

import (
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/keys"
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

	hintf("advanced: Enter keeps the default in [ ]")

	var err error

	d := distro.MustGet(o.distribution)

	if !o.set["talos-version"] {
		if o.talosVersion, err = p.askValid(d.Title+" version", o.talosVersion, checkVersion); err != nil {
			return err
		}

		o.talosVersion = withV(o.talosVersion)
	}

	if o.distribution == distro.HeimdallOS && !o.set["extensions-version"] {
		hintf("its official extensions come from a siderolabs/extensions release built for its kernel")

		if o.extensions, err = p.askValid("siderolabs/extensions release", o.extensions, checkVersion); err != nil {
			return err
		}

		o.extensions = withV(o.extensions)
	}

	if !o.set["kubernetes-version"] {
		if o.kubeVersion, err = p.askValid("Kubernetes version new machines get", withV(o.kubeVersion), checkVersion); err != nil {
			return err
		}

		o.kubeVersion = withV(o.kubeVersion)
	}

	if !o.set["arch"] {
		arm := "arm64 machines"
		if o.distribution == distro.HeimdallOS {
			arm += " (HeimdallOS builds amd64 only so far)"
		}

		if o.arch, err = p.choose("Which architecture", []choice{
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
		hintf("NTP: a server on your own network answers sooner, if there is one")

		if o.ntp, err = p.askValid("NTP servers, comma-separated", o.ntp, checkNTP); err != nil {
			return err
		}
	}

	if !o.set["install-disk"] {
		how, err := p.choose("Which disk do the machines install on", []choice{
			{"pick", "one of its own, which bootstrap lists before it touches any; a machine with a single NVMe disk gets that one unasked"},
			{"selector", "the one that a Talos disk selector of yours matches"},
		}, "pick")
		if err != nil {
			return err
		}

		if how == "selector" {
			hintf("the install disk is wiped: match only the OS disk, never the boot medium or data disks,")
			hintf(`e.g. disk.transport == "nvme" && disk.size < 300u * GB; %s lists a machine's disks`,
				code("thyra hardware report"))

			if o.installDisk, err = p.askValid("Install disk, a Talos disk selector", o.installDisk, checkDiskSelector); err != nil {
				return err
			}
		}
	}

	if !o.set["control-plane-workloads"] {
		if o.cpWorkloads, err = p.yesNo("Let control planes run ordinary pods too? Suits a small cluster", o.cpWorkloads); err != nil {
			return err
		}
	}

	if !o.set["key-type"] && !w.Has(workspace.CADir) {
		def := string(keys.DefaultKeyType)
		if o.keyType != "" {
			def = o.keyType
		}

		if o.keyType, err = p.choose("Key type of the private CA, for Thyra's and zot's certificates", []choice{
			{string(keys.ECDSAP384), "ECDSA P-384, as Talos makes its own CAs"},
			{string(keys.ECDSAP256), "ECDSA P-256, for clients that lack P-384"},
		}, def); err != nil {
			return err
		}
	}

	return nil
}
