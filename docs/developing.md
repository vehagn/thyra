# Working on Thyra

## This repository

```
thyra/                Thyra (Go): the CLI and the server
  api/v1alpha1/       Thyra's own documents: Cluster, Machine, RolloutPolicy, Context
  modules/            what a cluster can have: Cilium, Flux, tuppr, and so on, a package for each
  scaffold/           what thyra init writes into a cluster's repository
  workspace/          the .thyra folder
  keys/               secrets bundle, private CA, Secure Boot keys
  imager/             boot ISOs and installers with the Talos imager; thyra node flash
  zot/                the registry cache: zot's config and the machines' mirrors
  render/             machine configs from machineconfig/
  hardware/           a machine's hardware from its Talos API, and which disks its selectors match
  source/             fetching git
  plan/               what a commit would change
  gates/              health gates
  rollout/            sync: dry-run, apply, drain, reinstall, bootstrap
  state/              what Thyra remembers between runs
  e2e/                end-to-end scenarios against the test lab (build tag e2e)
hack/lab/             the test lab: Talos VMs that boot like bare-metal nodes
docs/                 what the README points to
.devcontainer/        development container with every tool the recipes need
justfile              working on Thyra: `just thyra install|test|check`, `just lab ...`, `just release`
```

## Adding a module

A module is something a cluster can have in addition to Talos and Kubernetes. At the moment there are modules
for Cilium, Flannel, Flux, tuppr, and zot.

Each module is a small Go package with everything we need to know about it, i.e. the question to ask, its flags,
and the files it adds. The modules are compiled into Thyra, so you can't add one from a cluster's repository.

As an example, we can create a module for [Argo CD](https://argo-cd.readthedocs.io). We start with a package in
`thyra/modules/argocd`, and a manifest for the bootstrap to apply

```
modules/argocd/
  argocd.go
  files/bootstrap/30-argocd.yaml.tmpl
```

Next, we describe the module in `argocd.go`

```go
// Package argocd is the module for Argo CD.
package argocd

import (
	"embed"
	"io/fs"

	"github.com/vehagn/thyra/thyra/modules"
)

//go:embed files
var files embed.FS

// renovate: datasource=github-releases depName=argoproj/argo-cd
const Version = "v3.2.0"

// New is the module.
func New() *modules.Module {
	content, _ := fs.Sub(files, "files")

	return &modules.Module{
		Name: "argocd", Title: "Argo CD", Stage: modules.Addons,
		Flag: "argocd", Usage: "install Argo CD",
		Question: func(*modules.Cluster) (string, bool) { return "Add Argo CD?", false },
		Files:    content,
		Data:     struct{ Version string }{Version},
	}
}
```

Lastly, we add `argocd.New()` to `newModules` in `thyra/modules.go`, and that's it!

`thyra init` should now ask if you want Argo CD, or you can answer in advance with `--argocd`. If you say yes,
`thyra bootstrap` applies the manifest once Kubernetes is up and running.

The top folder in `files/` decides where a file ends up

| Folder | Goes to |
|---|---|
| `machineconfig/` | the cluster's folder, as Talos documents for `common/`, `controlplane/` or `worker/` |
| `bootstrap/` | `bootstrap/`, which `thyra bootstrap` applies once, in alphabetical order |
| `flux/` | the folder that Flux syncs, if the cluster has Flux |
| `infrastructure/` | `infrastructure/<module>/`, for a Kustomization in `flux/` to apply |

Files ending in `.tmpl` are templates, though with `[[ ]]` instead of the usual curly braces. Here you can use the
settings of the cluster, e.g. `[[ .Name ]]`, as well as the module's own `Data`, e.g. `[[ .Module.Version ]]`.

This is enough for most modules. For those that need more, you can also set the following fields

| Field | Used for |
|---|---|
| `Choice` | picking one of several modules, e.g. a CNI |
| `Ask` | asking in another way than with a yes or no question |
| `Setup` | asking for more if the answer is yes |
| `Flags` | more flags than the one that turns it on. With `ui.More` you only ask about one if `--advanced` is used |
| `Kubernetes` | anything that has to be done once Kubernetes answers, e.g. creating a *Secret* |
| `Ready` | holding back the module's file until it can start |
| `Networks` | what the module needs to support VLANs and bridges |

If a sync has to wait for the module, you can add a health gate for it with `gates.Always`. Take a look at the tuppr
module for an example.

To check your new module you can run the tests. `TestModules` checks that all the modules have what they need, and
`TestModulesRender` checks that Talos accepts the configuration with all of them turned on.

You can also add a distribution to the list in `thyra/distro`.

## Releasing Thyra

`just release 0.2.0` tags main's head `thyra/v0.2.0`, signed with your git signing key
(GnuPG or SSH), with the release notes in the tag's message: the commits since the last
release, grouped into breaking changes, features, fixes and the rest by their
conventional-commit type, opened in your editor to tidy. It asks before it pushes main
and the tag. CI then runs the tests, builds `thyra-<os>-<arch>` for Linux and macOS
(amd64 and arm64), checks that each says it is that release, and makes the GitHub
release from the tag's notes with the binaries and `SHA256SUMS` attached. A version with
a suffix, `0.2.0-rc.1`, is a pre-release. The tag is `thyra/v…` because the Go module is
in `thyra/`. Nothing in the repository holds the version, so there is nothing to bump:
the build takes it from the tag, and `thyra version` also names the commit it was built
from.

## Test lab

`just lab up` starts Thyra on this machine and four Talos VMs shaped like small bare-metal nodes, and
`just lab e2e` drives Thyra through all that it does against them. It is the "single-host
virtualisation lab" layer of [Dataverket](https://github.com/dataverket-org)'s test
environments (their ADR 003), and borrows from their akkurat-nok-nett workshop: machines
boot a fixed ISO, ask an HTTP service what to do, and install.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TB
  subgraph l0["Unit tests (every push)"]
    u["go test: fakes for Talos,<br/>client-go fake clientset, httptest"]
  end
  subgraph l2["Lab (CI on changes to thyra/ or hack/, nightly, by hand)"]
    direction LR
    th["thyra serve<br/>on the bridge gateway"]
    subgraph vms["Talos VMs (QEMU, KVM or hvf)"]
      v1["lab-01"]
      v2["lab-02"]
      v3["lab-03"]
    end
    e2e["thyra/e2e<br/>(build tag e2e)"]
    e2e -- "CLI and HTTP only" --> th
    vms -- "talos.config" --> th
    th -- "Talos API" --> vms
  end
  subgraph l3["Hardware (by hand)"]
    hw["your machines: their boot medium,<br/>NICs and real disks"]
  end
  l0 --> l2 --> l3
  linkStyle default stroke:#857d69,stroke-width:2px
```

*The layers of testing. The lab talks to Thyra the way you do, through the CLI and HTTP.*

```
just lab up        # Thyra on :18080, and VMs that boot and wait as pending machines
just lab status    # the VMs, and what Thyra has seen
just lab e2e       # every scenario in order; `just lab e2e enrol` runs one
just lab destroy   # stop Thyra, remove the VMs (downloaded ISOs stay in build/lab-cache)
```

The VMs run the host's architecture, so nothing is nested or emulated:

| Host | VMs | Extensions | Needs |
|---|---|---|---|
| Apple silicon Mac | arm64, QEMU with `hvf` | none, unless `LAB_SCHEMATIC` names a schematic file | `brew install qemu siderolabs/tap/talosctl just yq jq go zstd` |
| x86_64 Linux | amd64, QEMU with KVM | the same | `/dev/kvm`, QEMU, talosctl, just, yq, jq, go, zstd, passwordless sudo |

`talosctl cluster create` needs sudo on both, for the bridge and the VMs' network. With
`LAB_HOST=<ssh host>`, the lab recipes copy this checkout to that machine and run there,
so a Mac can drive the x86 lab. `.thyra/` and `build/` are not copied.

Each VM has a virtio OS disk, an mmc disk in place of a boot medium, and an NVMe disk in
place of a data drive. They boot an Image Factory ISO whose kernel arguments point
`talos.config` at Thyra on the bridge gateway (`10.5.0.1`), the way a node's boot ISO does. One
enrolment token, made fresh by `just lab up`, serves every VM. `talosctl` only makes the
network and the VMs (`--skip-injecting-config`), and every config comes from Thyra.

Thyra serves HTTPS with a certificate from a private CA that `just lab up` makes for the lab
(`build/lab/tls/`). The VMs trust it the way nodes do with `THYRA_TLS=files`: a
`talos.config.early` kernel argument carries a `TrustedRootsConfig` with the CA, which
Talos loads before it fetches `talos.config`. The scenarios trust it through
`THYRA_CA_CERT`. `LAB_TLS=off` runs the lab over plain HTTP instead.

The scenarios run in order, each building on the one before:

| Scenario | What it checks |
|---|---|
| `token` | Thyra serves an approved config only for the right token, and only once |
| `enrol` | the VMs show up as pending. With a Machine and a rendered config, which the test hands to Thyra as bootstrap does, each fetches its config, installs onto its OS disk, comes back with its name, and leaves the boot medium and data disks alone |
| `bootstrap` | etcd starts on lab-01. `talosctl health` passes and etcd has one member per VM |
| `sync` | a change that isn't committed leaves the plan alone. The commit that sets a sysctl plans as an apply, `thyra sync` rolls it out, and every node has the value |
| `gates` | an `http` gate held at 503 blocks the rollout at the first node's `gate_before` with nothing changed, and it finishes in node order once the gate opens. `paused: true` stops a sync until it is lifted |
| `upgrade` | a second schematic at the same Talos version plans an upgrade (a reinstall) everywhere. `thyra sync` drains, reinstalls and uncordons one machine at a time, and each comes back on a new boot with the new kernel argument |
| `serve` | a `thyra serve` holding the bundle rolls out a new commit by itself while it runs; stopped, it leaves a plan with nothing to do |
| `reset` | `thyra node reset` wipes the last machine's STATE and EPHEMERAL partitions after it left etcd; it comes back in maintenance mode, and the next plan installs it again. Every plan in the lab also checks `--detailed-exitcode` |

They run on three amd64 VMs in CI, in about ten minutes. `reset` runs last, and leaves
the lab with one control plane fewer.

Settings, all from the environment: `LAB_NODES` (4), `LAB_MEMORY` (3GiB), `LAB_CPUS` (2),
`LAB_ARCH`, `LAB_SCHEMATIC` (a schematic file; vanilla Talos without), `LAB_TLS` (`private-ca` or `off`), `LAB_THYRA_PORT` (18080), and `LAB_CIDR`
(10.5.0.0/24) with `LAB_GATEWAY` (10.5.0.1).

### The walkthrough

`just lab walkthrough` is the other way round from the scenarios: instead of driving Thyra's
binary with settings of its own, it does what [Getting started](bootstrap.md#what-bootstrap-does) says, as a new
user would, with Secure Boot on. It builds the CLI, starts an empty repository with a remote, runs
`thyra init`, edits the schematic (an extension and a kernel argument), registers it, pushes a
signed installer to a registry it starts, and runs `thyra bootstrap --nodes 2 --shared-iso` on a
terminal. When the ISO is there it powers on VMs that have UEFI firmware in setup mode, a TPM, two
NICs and a second disk. It answers what bootstrap asks, the install disk among it, and pulls a
cable to tell the NICs apart. A third machine joins with `thyra node add`, while the first two
stay as they are. For each machine Thyra must have named the disk it wipes, and each must have
installed once. Then every node must report `secureBoot: true` and run the schematic's extension
and kernel argument; a second `thyra bootstrap` must change nothing; a sysctl must roll out with
`thyra sync`, and an upgrade to a second signed installer too. A machine that a network document
cuts off must come back by itself. A pod must find a volume on every machine's second disk. With
`thyra bootstrap --advanced`, VMs can join `lan` and VLAN 30, and the control planes share an
address for the Kubernetes API. A pod in place of a VM joins both networks through Multus, and has
to answer there, while the pods on all machines still reach each other, the Kubernetes API, and
what is outside the cluster. Then `thyra node replace --reboot` installs the third machine again,
which must come back with the settings it had and what was on its second disk, and
`thyra node remove` takes it out. That one comes back with an old install on another disk, and
Thyra must say that it stopped. In the end every machine is wiped, and a new clone of the repository
and a `thyra backup` must be enough to get the cluster back, with Kubernetes back to how it was at the
time of the backup. It needs Linux on amd64 with KVM, `swtpm`, `tcpdump`, `crane`,
`kubectl` and a container engine that can run privileged containers, and CI runs it next to the
lab: once on Talos Linux with three control planes, Flannel and DHCP, and with partitions and
these networks from the start, and once on HeimdallOS with one control plane and two workers,
Cilium with encryption between pods, and static addresses, where the volume (written by hand) and the networks come once the
cluster is up (`WALK_DISTRIBUTION=heimdallos`, at `HEIMDALLOS_VERSION`, where every node must also
run that version). `WALK_SECUREBOOT=false` leaves Secure Boot out, and
`just lab walkthrough destroy` removes everything.
