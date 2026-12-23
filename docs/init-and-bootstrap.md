# Decision trees for thyra init and thyra bootstrap

`thyra init` sets up the repository for a new cluster, and `thyra bootstrap` turns it into a running one.
Here we'll go through what they ask and what they do, first as an overview and then stage by stage.

If you're only looking for how to run them, you can skip this and take a look at
[Starting a cluster](bootstrap.md) instead.

## Overview

We start by preparing the [repository](#1-repository) and looking for an
[existing cluster](#2-existing-cluster), before we ask for the [settings](#3-settings) and write the
[files and keys](#4-files-and-keys). That's all `thyra init` does.

Next, `thyra bootstrap` asks for the number of [machines](#5-machines), and waits while you
[boot them](#7-booting-the-machines). With the machines up, we go through the [disks](#8-disks) and
[network ports](#9-network-ports) of each one. After a few [final questions](#10-final-questions) we
[install Talos](#11-installing-talos), and lastly [start Kubernetes](#12-starting-kubernetes).

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  init([thyra init]):::go --> s1["<b>1. Repository</b><br/>git repository and branch"]
  s1 --> s2["<b>2. Existing cluster</b><br/>keep the settings and keys, or start over"]
  s2 -- "no cluster, or start over" --> s3("<b>3. Settings</b><br/>cluster, network, security, images,<br/>and add-ons"):::ask
  s2 -- "keep" --> s4
  s3 -- "settings confirmed" --> s4["<b>4. Files and keys</b><br/>written to your computer"]
  s4 --> boot(["thyra bootstrap<br/>(runs stages 1–4 first)"]):::go
  boot --> s5("<b>5. Machines</b><br/>number of machines and control planes"):::ask
  s5 -- "running cluster<br/>with --advanced" --> s6("<b>6. Networks in a running cluster</b><br/>VLANs, bridges, and a storage network"):::ask
  s5 --> s7
  s6 -- "with new machines" --> s7("<b>7. Booting the machines</b><br/>commit, build the boot ISOs, and wait"):::ask
  s6 --> sync([Next: thyra sync]):::go
  s7 -- "for each new machine" --> s8("<b>8. Disks</b><br/>install disk and volumes"):::ask
  s7 -- "no new machines" --> s12
  s8 --> s9("<b>9. Network ports</b><br/>names and addresses"):::ask
  s9 -- "next machine" --> s8
  s9 --> s10("<b>10. Final questions</b><br/>extensions, watchdog, and wiping the disks"):::ask
  s10 -- "wipe confirmed" --> s11["<b>11. Installing Talos</b><br/>build the installer, and install"]
  s11 --> s12["<b>12. Starting Kubernetes</b><br/>etcd, Cilium, and Flux"]
  s12 --> up([The cluster is up and running]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

The green boxes are questions for you. In the overview they mark the stages where you should expect some
when setting up a new cluster. The dark boxes show where a stage starts and which one comes next.

In the stages below, the hexagons are checks that Thyra does by itself, and the red boxes are where it
stops.

Note that none of the cluster's files are written until you've confirmed the settings in stage 3, and that
no disks are touched until you've confirmed the wipe in stage 10.

### Answering in advance

Most of the questions have a flag, e.g. `--name` or `--secure-boot`, and many of them can also be set with an
environment variable. You can list them all by running `thyra init --help`.

With `--yes`, or without a terminal, we don't ask anything and use the defaults instead. The exception is
the disks, which we never guess. If the disk selector doesn't match exactly one disk, `--yes` stops with an
error, and without a terminal you need `--yes` to wipe anything at all.

You can press Ctrl-C at any question to stop. If a slow step doesn't stop right away, press it once more.

## thyra init

### 1. Repository

A cluster lives in a git repository, so we first make sure that there is one.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  start([thyra init]):::go --> repo{{Is the folder a git repository?}}
  repo -- yes --> branch
  repo -- no --> new["Run git init,<br/>or git clone with --clone"] --> branch{{Does the branch in --branch exist?}}
  branch -- "yes, or not given" --> on(["2. Existing cluster"]):::go
  branch -- "no, with --new-branch" --> make[Create the branch] --> on
  branch -- no --> err([Error: use --new-branch to create it]):::stop
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

### 2. Existing cluster

If the repository already has a cluster, we show its settings and ask if you want to keep them, which is
the default.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["2. Existing cluster"]):::go --> here
  here{{Is there a machineconfig/cluster.yaml?}}
  here -- no --> ask(["3. Settings"]):::go
  here -- yes --> keep("Keep these settings, or start over?"):::ask
  here -- "yes, but it's invalid" --> broken("Stop, or start over?"):::ask
  broken -- stop --> fix([Error: fix cluster.yaml]):::stop
  broken -- start over --> keys
  keep -- start over --> keys("Keep the keys?"):::ask
  keep -- keep --> has{{Are the keys in .thyra/?}}
  keys --> known{{Are there any machines in git?}}
  known -- no --> aside
  known -- yes --> sure("Start over?"):::ask
  sure -- no --> same([Stopped: nothing has been changed]):::stop
  sure -- yes --> aside["Move the old files to .thyra.reset-time/"] --> ask
  has -- yes --> files(["4. Files and keys"]):::go
  has -- "no, e.g. in a fresh clone" --> fresh("Create new keys?"):::ask
  fresh -- yes --> files
  fresh -- no --> copy([Stopped: copy or restore .thyra/ first]):::stop
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If you keep the settings, flags like `--name` and `--zot` have no effect, and you'll get a warning about it.
To change a setting, edit its file instead.

If you start over, the default is to keep the keys. With new ones you can no longer reach a cluster that's
still running, and you have to make new boot media. If you use Secure Boot, you also have to enrol the new keys
in the firmware.

Starting over doesn't delete anything. We stop zot, and move the old files to a folder named
`.thyra.reset-<time>/`. It doesn't wipe any machines either, so you should do that first with
`thyra node reset`, while Thyra still knows about them. You can also start over by running
`thyra reset --scaffold`.

The keys aren't in git, so a fresh clone doesn't have them. We can generate new ones, though they won't work
with the machines you already have. You should therefore copy `.thyra/` from the other computer, or restore it
from a [backup](backup.md).

### 3. Settings

These are the questions for a new cluster. The defaults are listed in the table below.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["3. Settings"]):::go --> name
  name("What should the cluster be called?"):::ask --> dist("Which distribution?"):::ask
  dist --> addr("How should the machines<br/>get their addresses?"):::ask
  addr --> url("Which address can the machines<br/>reach Thyra at?"):::ask
  url --> cni("Which CNI?"):::ask
  cni --> sb("Use Secure Boot with your own keys?"):::ask
  sb --> zot("Where should the registry cache run?"):::ask
  zot --> own{{"Do we need our own installer,<br/>but have no registry cache?"}}
  own -- yes --> repo("Which repository should the installer go to?<br/>Is that repository private?"):::ask --> flux
  own -- no --> flux("Add the Flux Operator?"):::ask
  flux -- "yes, but there's no remote" --> remote("Where can Flux pull the repository from?"):::ask --> tuppr
  flux --> tuppr("Let tuppr upgrade Talos and Kubernetes?"):::ask
  tuppr --> all("Use these settings?"):::ask
  all -- yes --> files(["4. Files and keys"]):::go
  all -- "no, keep my answers<br/>as defaults" --> again(["3. Settings"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

With `--advanced` you get a few more questions, which are marked in the second column.

| Question | `--advanced` | Default |
| --- | --- | --- |
| **Cluster** | | |
| Name | | the name of the folder |
| Distribution, either `heimdallos` or `talos` | | `heimdallos` |
| Versions of the distribution, its extensions, and Kubernetes | yes | the ones this version of Thyra is made for |
| Architecture, if the distribution has more than one | yes | `amd64` |
| **Network** | | |
| Addresses, either `dhcp` or `static` | | `dhcp` |
| Address where the machines can reach Thyra | | `https://<your computer>:8443` |
| NTP servers | yes | `time.cloudflare.com` |
| CNI, either [`cilium`](https://cilium.io) or [`flannel`](https://github.com/flannel-io/flannel) | | `cilium` |
| [Encryption between pods](networks-and-disks.md#encryption-between-pods) on different machines, if the CNI is Cilium | yes | no |
| **Security** | | |
| Secure Boot with your own keys | | no |
| Post-quantum certificates for the Talos API | yes | yes, from Talos 1.15 |
| Key type of the private CA | yes | `ecdsa-p384` |
| **Images** | | |
| Registry cache, either here, elsewhere, or none | | here with Secure Boot or HeimdallOS, otherwise none |
| Repository for our own installer | with a registry cache | in the registry cache |
| **Machines** | | |
| Install disk, either picked during the bootstrap or by a disk selector | yes | picked during the bootstrap |
| Ordinary pods on control planes | yes | yes |
| **Add-ons** | | |
| [Flux Operator](https://fluxcd.control-plane.io/operator/) | | no |
| URL that Flux can pull from, if the repository has no remote | | |
| tuppr for upgrades | | yes with Flux, otherwise no |

We need our own installer for Secure Boot and for HeimdallOS, since the
[Image Factory](https://factory.talos.dev) can't sign with your keys, and only has Talos Linux. The registry
cache, [zot](https://zotregistry.dev), is a convenient place to keep it. Without one, we have to ask for a
repository in another registry.

[tuppr](https://github.com/home-operations/tuppr) gets full access to the Talos API. It's installed by Flux, so
without Flux you have to install it yourself.

Lastly, we list all the settings and ask if you want to use them. If you spot a mistake, answer `n` to go
through the questions again with your previous answers as defaults.

### 4. Files and keys

With the settings confirmed, we can write them to disk.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["4. Files and keys"]):::go --> new
  new{{Are the settings new?}}
  new -- no --> keys
  new -- yes --> write["Write the settings and the files<br/>from each module"] --> other{{Is the installer in another registry?}}
  other -- yes --> login("Which login should the machines use?"):::ask --> push["Check that we can push to it"] --> keys
  other -- no --> keys["Generate the missing keys"]
  keys --> adv{{Running with --advanced?}}
  adv -- yes --> more("Set up VLANs, bridges for VMs,<br/>or a storage network?<br/>Set up partitions for your own data?"):::ask --> done
  adv -- no --> done([Next: thyra bootstrap]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

The cluster's configuration goes in `machineconfig/`. Some modules add more, e.g. Cilium and Flux, which put
files in `bootstrap/`.

Everything secret goes in `.thyra/`, which git ignores. This includes the Talos secrets, Thyra's private CA,
and the Secure Boot keys. Keys that are already there are left alone.

If the installer is in a private registry, the machines need a login to pull it. Make sure to use a token with
read-only access, since it ends up on every machine.

The questions about networks and partitions depend on the hardware. If you answer yes to them here, you'll get
the rest during the bootstrap.

## thyra bootstrap

### 5. Machines

We start by making sure that the settings are in place, before we ask for the number of machines.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  start([thyra bootstrap]):::go --> tools{{"Are git, and podman or Docker, ready to use?"}}
  tools -- no --> err([Error: with what is missing]):::stop
  tools -- yes --> init["Run thyra init (stages 1–4)"] --> new{{Are the settings new?}}
  new -- yes --> begin("Start the bootstrap?"):::ask
  begin -- no --> later([Stopped: run it again when ready]):::stop
  begin -- yes --> left
  new -- no --> left{{Are machines from an earlier run waiting?}}
  left -- yes --> cont("Continue with them?"):::ask --> many
  left -- no --> many("How many machines?"):::ask
  many --> choice{{"Is there a choice of control planes?"}}
  choice -- yes --> cps("How many control planes?"):::ask --> alive
  choice -- no --> alive{{Do all the installed machines answer?}}
  alive -- no --> wiped("Was it wiped?"):::ask --> adv
  alive -- yes --> adv{{"Running cluster with --advanced?"}}
  adv -- no --> on(["7. Booting the machines"]):::go
  adv -- yes --> nets(["6. Networks in a running cluster"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

You can answer with a number or with a list of names. The default is one machine. If the cluster already has
machines, we ask for how many more there are, and the default is none.

A cluster with three or more machines gets three control planes by default, and a smaller one gets a single
control plane. The number has to be odd, since etcd needs a majority to work. We don't ask if there's only one
machine, or if you already have three control planes. In the latter case the new machines become workers.

If an installed machine doesn't answer, it might just be turned off, so the default is that it wasn't wiped.
If it was, we install it again with the settings in its file. When restoring from a backup with
`--restore-etcd` we expect the machines to be wiped, so there the default is yes.

### 6. Networks in a running cluster

If you want VLANs, bridges for virtual machines, or a storage network in a cluster that's already running, you
can add them with `--advanced`. A new cluster gets the same questions in [stage 9](#9-network-ports).

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["6. Networks in a running cluster"]):::go --> want
  want("Set up VLANs, bridges for VMs,<br/>or a storage network?"):::ask
  want -- no --> on(["7. Booting the machines"]):::go
  want -- yes --> read["Read the ports and addresses<br/>of each machine"]
  read -- "no answer" --> err([Error: nothing has been changed]):::stop
  read --> nets("Questions about the networks,<br/>and the address of each machine"):::ask
  nets --> commit("Commit message?"):::ask --> say["List the remaining steps"] --> new{{Any new machines?}}
  new -- yes --> on
  new -- no --> sync([Next: thyra sync]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

Some choices can't be changed in a running cluster, so we don't ask about them. This applies to the subnets for
pods and services, and to the network that Kubernetes and etcd use.

The machines don't change until you run `thyra sync`. We list the remaining steps at the end, and they're
explained in [Networks and disks](networks-and-disks.md).

### 7. Booting the machines

Before we boot anything, we commit the configuration and build the boot media.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["7. Booting the machines"]):::go --> try
  try["Render the config of each new machine"] -- "invalid" --> err([Error: fix the config]):::stop
  try --> msg("Commit message?"):::ask
  msg -- "n" --> staged([Stopped: the changes are still staged]):::stop
  msg --> last{{Is this the last commit?}}
  last -- yes --> push("Push to origin?"):::ask --> zot
  last -- no --> zot["Start zot, or check that it answers"]
  zot --> iso["Build the missing boot ISOs"] --> thyra["Start Thyra, if it isn't running already"]
  thyra --> wait["Wait for the machines to boot"]
  wait -- "timeout" --> out([Error: run it again to keep waiting]):::stop
  wait --> on(["8. Disks"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

You can press Enter to use the suggested commit message, type your own, or answer `d` to take a look at the
diff first.

Thyra reads the local repository, so you don't have to push for the machines' sake. We only ask once, after the
last commit, and the default is no. Flux does need the commit though, so with Flux we ask in
[stage 12](#12-starting-kubernetes) instead.

Each machine gets a boot ISO with its own token. If you'd rather use the same ISO for all of them, you can do so
with `--shared-iso`.

We then wait for the machines to boot and ask Thyra for their configuration. If one of them stops because it
finds an old installation, we tell you about it. If we haven't heard from any of them after two minutes, we list
what might be wrong.

### 8. Disks

The machines are now running from their boot media, and nothing has been installed yet. This allows us to read
their hardware through the Talos API before deciding what to do with it.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["8. Disks"]):::go --> read
  read["Read and show the hardware"] --> one{{Does the disk selector match exactly one disk?}}
  one -- "no, with --yes" --> err([Error: no disks have been touched]):::stop
  one -- no --> disk("Install on which disk?"):::ask --> first
  one -- yes --> first{{"First machine of a new cluster,<br/>with --advanced?"}}
  first -- yes --> vols("How much of the disk should Talos use?<br/>Add a volume?"):::ask --> room
  first -- no --> room{{Is there room for all the volumes?}}
  room -- yes --> on(["9. Network ports"]):::go
  room -- "the disk is in use" --> wipe("Wipe it as well?"):::ask --> room
  room -- no --> without("Continue without the volume<br/>on this machine?"):::ask
  without -- yes --> room
  without -- no --> stop([Stopped: no disks have been touched]):::stop
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

The disk you pick is saved as a disk selector in `common/install.yaml`. We select by model if we can, so that
the same selector works for all machines with the same hardware. If a machine is different, the selector goes in
its own file instead.

With `--advanced` you can also set aside some of the disk for your own data. A volume has a name, a disk, a size,
and either a filesystem or nothing at all (`raw`). The volumes are written to `common/volumes.yaml`.

If a disk has something on it already, the default is to leave it alone.

### 9. Network ports

Talos has names like `enp2s0` for the network ports. Here we give them names that are easier to remember, before
we set up the addresses.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["9. Network ports"]):::go --> named
  named{{Do the ports have names already?}}
  named -- yes --> static
  named -- no --> list["List all the ports"] --> pull("Pull a cable out, or plug one in"):::ask
  pull -- "a port changed" --> name("What should the port be called?"):::ask
  name -- "more ports" --> pull
  name --> static
  pull -- Enter --> rest("What should each of the<br/>remaining ports be called?"):::ask --> static
  static{{Static addresses?}}
  static -- yes --> addr("Which address, gateway, and DNS servers?"):::ask --> adv
  static -- no --> adv{{"First machine of a new cluster,<br/>with --advanced?"}}
  adv -- yes --> nets("Questions about the networks"):::ask --> try
  adv -- no --> try["Try the network for a minute"]
  try -- "no contact, so<br/>we revert it" --> static
  try -- "it works" --> on(["10. Final questions"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

The easiest way to find out which port is which is to pull a cable, and see which one we report. You can also
press Enter to go through the list instead. Don't worry if you pull the cable that connects the machine to
Thyra, we'll just wait until it's plugged back in.

The port that reached Thyra is called `lan` by default, and the others keep the name from Talos. The names are
saved in `common/links.yaml`, so you only have to do this once for machines with the same hardware.

If you've chosen static addresses, the default is the address that the machine has from DHCP.

With `--advanced` we also ask about VLANs, bridges, and subnets, which you can read more about in
[Networks and disks](networks-and-disks.md).

Before moving on, we let the machine try its new network for a minute. If Thyra can't reach it, the machine goes
back to what it had, and we ask again. A machine that only uses DHCP has nothing to try, so we skip this.

### 10. Final questions

We now know enough about the hardware to suggest a few additions, before we ask for permission to wipe the disks.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["10. Final questions"]):::go --> ext
  ext{{"Is the hardware missing any extensions?"}}
  ext -- yes --> add("Add them?"):::ask --> dog
  ext -- no --> dog{{New cluster with a hardware watchdog?}}
  dog -- yes --> use("Use the hardware watchdog?"):::ask --> wipe
  dog -- no --> wipe("Wipe these disks?"):::ask
  wipe -- "p" --> pick("Pick other disks"):::ask --> wipe
  wipe -- no --> stop([Stopped: no disks have been touched]):::stop
  wipe -- yes --> write["Write a file for each machine"] --> msg("Commit message?<br/>Push to origin?"):::ask --> on(["11. Installing Talos"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

Extensions add drivers and firmware to Talos, e.g. microcode for the CPU. If all the machines in a new cluster
need the same one it's added to `cluster.yaml`, otherwise it's added to the machines that need it. The default is
to add them, and to use the hardware watchdog if there is one.

The default for wiping the disks is no, though `--yes` answers yes. If you answer no, the machines are left
waiting, and you can continue with them by running `thyra bootstrap` again.

### 11. Installing Talos

With everything decided, we can install Talos on the machines.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["11. Installing Talos"]):::go --> own
  own{{Do we need our own installer?}}
  own -- no --> reg["Register the schematics<br/>with the Image Factory"] --> install
  own -- yes --> has{{Is it in the registry?}}
  has -- yes --> install
  has -- no --> build["Build and push it"] --> install
  has -- "no answer" --> allow{{Running with<br/>--allow-unreachable-installer?}}
  allow -- no --> err([Error: we can't reach the registry]):::stop
  allow -- yes --> install["Send each machine its config,<br/>and wait for it to install and reboot"]
  install --> on(["12. Starting Kubernetes"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If we can't reach the registry from here, but you know that the machines can and that the installer is there,
you can use `--allow-unreachable-installer` to continue anyway.

### 12. Starting Kubernetes

The control planes are now running from their own disks, and are waiting for someone to start etcd.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["12. Starting Kubernetes"]):::go --> runs
  runs{{Is etcd already running?}}
  runs -- no --> etcd["Start etcd on the first control plane,<br/>either empty or from a snapshot"] --> workers
  runs -- yes --> workers["Wait for the workers and Kubernetes"]
  workers --> apply["Apply the files in bootstrap/"] --> flux{{Does Flux need a commit<br/>that isn't pushed yet?}}
  flux -- yes --> push("Push it now?"):::ask
  push -- yes --> ready
  push -- no --> later["Leave Flux for the next<br/>thyra bootstrap"] --> ready
  flux -- no --> ready["Wait for every node to be Ready"] --> done([The cluster is up and running]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If you're restoring a cluster from a [backup](backup.md), etcd starts from the snapshot given by
`--restore-etcd`.

The workers have to wait for etcd, since a control plane has to sign their certificates first.

Next, we apply the files in `bootstrap/` in alphabetical order. Each file is only applied once, and we keep track
of them in a *ConfigMap* called `thyra-bootstrap` in the `kube-system` namespace.

If everything went well, you should now have a running cluster, as well as a `talosconfig` and a `kubeconfig` in
`.thyra/`.

## Running it again

You can run both commands again in the same repository. They then show the existing settings, and only do what's
missing.

If `thyra bootstrap` was interrupted, it continues where it left off. A machine that was waiting for you to pick
a disk is still waiting, or asks again after you've restarted it. A machine that already has a file in `machines/`
gets its configuration and installs without any more questions, unless you've reset it since with
`thyra node reset`.

You can also run it again to add more machines to a cluster, though `thyra node add <name>` does the same with
fewer steps. It also asks if the new machine should have [different settings](machines.md#different-machines) from the
others.
