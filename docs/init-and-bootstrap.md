# Decision trees for thyra init and thyra bootstrap

Setting up a cluster with Thyra takes two commands. `thyra init` creates the repository, and `thyra bootstrap`
turns it into a running cluster. They ask quite a few questions along the way, though which ones depends on what
you've answered so far and what hardware you have.

In this article we map out all of it. We start with an overview, before we dig into each of the twelve stages.
If you'd rather just get your hands dirty, head over to [Starting a cluster](bootstrap.md) instead.

## Overview

The first four stages belong to `thyra init`. It makes sure that there's a [repository](#1-repository), looks
for an [existing cluster](#2-existing-cluster) in it, asks for the [settings](#3-settings), and writes the
[files and keys](#4-files-and-keys).

The rest belong to `thyra bootstrap`. Here we decide on the number of [machines](#5-machines) and
[boot them](#7-booting-the-machines), before we go through the [disks](#8-disks) and
[network ports](#9-network-ports) of each one. After some [final questions](#10-final-questions), Thyra
[installs Talos](#11-installing-talos) and [starts Kubernetes](#12-starting-kubernetes).

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  init([thyra init]):::go --> s1["<b>1. Repository</b><br/>git repository and branch"]
  s1 --> s2["<b>2. Existing cluster</b><br/>keep the settings and keys, or start over"]
  s2 -- "no cluster, or start over" --> s3("<b>3. Settings</b><br/>cluster, network, security, images,<br/>and add-ons"):::ask
  s2 -- "keep" --> s4
  s3 -- "settings confirmed" --> s4["<b>4. Files and keys</b><br/>written to your computer"]
  s4 --> boot(["thyra bootstrap<br/>(runs stages 1–4 first)"]):::go
  boot --> s5("<b>5. Machines</b><br/>number of machines and control plane nodes"):::ask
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

*The twelve stages. Green boxes are where you should expect questions.*

The dark boxes show where a stage starts, and which one comes next. In the stages below you'll also find
hexagons, which are checks that Thyra does by itself, and red boxes, which are where it stops.

Two of the stages are worth remembering. Nothing about the cluster is written to your computer before you've
confirmed the settings in stage 3, and no disks are touched before you've confirmed the wipe in stage 10. Until
then you can press Ctrl-C at any question without breaking anything.

### Answering in advance

Most of the questions have a flag, e.g. `--name` or `--secure-boot`. To see all of them, run

```sh
thyra init --help
```

You can also skip the questions by adding `--yes`, which picks the default for everything you haven't given a
flag for.

The exception is the disks, since guessing wrong there can be rather unfortunate. If it isn't clear which disk
to install on, `--yes` stops with an error instead of picking one.

## thyra init

### 1. Repository

A cluster lives in a git repository, so we first need one of those. If you're not already in one, Thyra creates
it for you.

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

If there's already a cluster in the repository, Thyra shows you its settings and asks if you want to keep them.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["2. Existing cluster"]):::go --> here
  here{{Is there a cluster.yaml?}}
  here -- no --> ask(["3. Settings"]):::go
  here -- yes --> keep("Keep these settings, or start over?"):::ask
  here -- "yes, but it's invalid" --> broken("Stop, or start over?"):::ask
  broken -- stop --> fix([Error: fix cluster.yaml]):::stop
  broken -- start over --> keys
  keep -- start over --> keys("Which keys do you want to keep?"):::ask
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

If you keep the settings, there's nothing more to ask, and we skip ahead to [stage 4](#4-files-and-keys). Flags
like `--name` don't have any effect then. To change a setting you have to edit the file instead.

If you start over, the old files are moved to a folder called `.thyra.reset-<time>/`, so you can still get them
back. You're also asked which keys to keep, and keeping all of them is usually what you want. With new keys you
can't reach the machines that are still running, and you have to create new boot media for all of them. If you
use Secure Boot, you can also keep only those keys, so that you don't have to enrol new ones.

Note that starting over doesn't wipe any machines. If you want to do that as well, run `thyra node reset` first,
while Thyra still knows about them.

The keys aren't in git, so they're missing if you've just cloned the repository on another computer. Don't
create new ones in this case. Copy the `.thyra/` folder from the old computer instead, or restore it from a
[backup](backup.md).

### 3. Settings

Next up are the settings for a new cluster. The defaults are in the table below, and pressing Enter all the way
through gives you a cluster that should work fine for most.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["3. Settings"]):::go --> more("Go through the advanced settings too?"):::ask
  more --> name("What should the cluster be called?"):::ask
  name --> folder("Which folder should cluster.yaml,<br/>machineconfig/, and bootstrap/ go in?"):::ask --> dist("Which distribution?"):::ask
  dist --> addr("How should the machines<br/>get their addresses?"):::ask
  addr --> url("Which address can the machines<br/>reach Thyra at?"):::ask
  url --> cni("Which CNI?"):::ask
  cni --> sb("Use Secure Boot with your own keys?"):::ask
  sb -- yes --> crypt("Encrypt the disks?"):::ask --> zot
  sb -- no --> zot("Where should the registry cache run?"):::ask
  zot --> own{{"Do we need our own installer,<br/>but have no registry cache?"}}
  own -- yes --> repo("Which repository should the installer go to?<br/>Is that repository private?"):::ask --> flux
  own -- no --> flux("Add the Flux Operator?"):::ask
  flux -- yes --> synced("Which folder should Flux sync?"):::ask
  synced -- "there's no remote" --> remote("Where can Flux pull the repository from?"):::ask --> over
  synced --> over{{"Is the remote over SSH?"}}
  over -- yes --> key("Create an SSH key for Flux?"):::ask --> built
  over -- no --> built{{"Do we need our own installer?"}}
  built -- yes --> build("Build new installers in the cluster?"):::ask --> tuppr
  built -- no --> tuppr
  flux -- no --> tuppr("Let tuppr upgrade Kubernetes?"):::ask
  tuppr --> all("Use these settings?"):::ask
  all -- yes --> files(["4. Files and keys"]):::go
  all -- "no, keep my answers<br/>as defaults" --> again(["3. Settings"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If you say yes to the advanced settings you get even more questions, which are marked in the second column. You
can also add `--advanced` to get them right away.

| Question | Advanced | Default |
| --- | --- | --- |
| **Cluster** | | |
| Name | | the name of the folder |
| Folder for `cluster.yaml`, `machineconfig/`, and `bootstrap/` | | the top of the repository |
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
| Secure Boot with your own keys | | no, or yes if you already have the keys |
| [Encrypted disks](secure-boot.md#encrypting-the-disks), if you've said yes to Secure Boot | | yes |
| Post-quantum certificates for the Talos API | yes | yes, from Talos 1.15 |
| Key type of the private CA | yes | `ecdsa-p384` |
| **Images** | | |
| Registry cache, either here, elsewhere, or none | | here with Secure Boot or HeimdallOS, otherwise none |
| Repository for your own installer | with a registry cache | in the registry cache |
| **Machines** | | |
| Install disk, either picked during the bootstrap or by a disk selector | yes | picked during the bootstrap |
| Ordinary pods on control plane nodes | yes | yes |
| **Add-ons** | | |
| [Flux Operator](https://fluxcd.control-plane.io/operator/) | | no |
| Folder that Flux syncs, if you've added it | | `clusters/<name>` |
| URL that Flux can pull from, if the repository has no remote | | |
| [SSH key](bootstrap.md#ssh-key) for Flux, if the remote is over SSH and you haven't given it a token | | no, or yes if you already have the key |
| [Building new installers](images.md#building-in-the-cluster) in the cluster, if we need our own and you've added Flux | | no |
| tuppr for upgrading Kubernetes | | yes with Flux, otherwise no |

If you'd like a folder for each tool, answer `thyra` to the first question about folders, and e.g.
`flux/clusters/home` to the one about Flux. What Flux installs then goes in `flux/infrastructure/`. You'll find
all the folders in the list of settings at the end.

Some of the questions depend on each other. If you've picked HeimdallOS or Secure Boot we have to
[build our own installer](images.md#your-own-installer), and it has to be kept somewhere. The registry cache is
a convenient place for it, though if you don't want one, you're asked for a repository in another registry.

Building new installers in the cluster is convenient, though the cluster then gets a copy of the keys they're
signed with. Thyra lists [the dangers](security.md#keys-in-the-cluster) before you answer.

[tuppr](https://github.com/home-operations/tuppr) needs full access to the Talos API to do its job, and it's
installed by Flux. It's therefore only suggested if you've also added Flux.

Lastly, Thyra lists all the settings and asks if you want to use them. If you've made a mistake, answer `n` to
go through the questions again with your previous answers as the defaults.

### 4. Files and keys

With the settings confirmed, Thyra can write them to disk.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["4. Files and keys"]):::go --> new
  new{{Are the settings new?}}
  new -- no --> keys
  new -- yes --> write["Write the settings and the files<br/>from each module"] --> other{{Is the installer in another registry?}}
  other -- yes --> login("Which login should the machines use?"):::ask --> push["Check that we can push to it"] --> keys
  other -- no --> keys["Generate the missing keys"]
  keys --> adv{{Going through the advanced settings?}}
  adv -- yes --> more("Set up VLANs, bridges for VMs,<br/>or a storage network?<br/>Set up partitions for your own data?"):::ask --> done
  adv -- no --> done([Next: thyra bootstrap]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

The settings of the cluster go in `cluster.yaml`, and the configuration of the machines in `machineconfig/`. What's
needed to get Kubernetes going, e.g. Cilium and Flux, goes in `bootstrap/`. All of it is in the folder you picked.

Everything secret goes in `.thyra/`, which git ignores. Keys that are already there are left alone.

If you said yes to an SSH key for Flux, Thyra now shows you the public part of it. Add this to the repository as a
[deploy key](bootstrap.md#ssh-key) before Flux needs it in [stage 12](#12-starting-kubernetes).

If the installer is in a private registry, the machines need a login for it. Make sure to use one that can only
read, since it ends up on every machine. If the cluster builds the installers, you're also asked for a login
that can push.

You might notice that the questions about networks and partitions are a bit vague here. That's because we don't
know anything about the hardware yet, so the rest of them have to wait until the machines are up.

## thyra bootstrap

### 5. Machines

`thyra bootstrap` first goes through the four stages above, so you can start here if you're in a hurry. If
everything is already in place, this only takes a moment.

Next, we decide how many machines there should be.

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
  many --> choice{{"Is there a choice of control plane nodes?"}}
  choice -- yes --> cps("How many control plane nodes?"):::ask --> alive
  choice -- no --> alive{{Do all the installed machines answer?}}
  alive -- no --> wiped("Was it wiped?"):::ask --> class
  alive -- yes --> class{{"Do you have any classes?"}}
  class -- yes --> type("Which extra settings should<br/>each new machine get?"):::ask --> adv
  class -- no --> adv{{"Running cluster with --advanced?"}}
  adv -- no --> on(["7. Booting the machines"]):::go
  adv -- yes --> nets(["6. Networks in a running cluster"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

You can answer with a number, or with a list of names if you've already come up with some. If the cluster
already has machines, the question is how many *more* there are.

With three or more machines, the default is to have three control plane nodes. With fewer you get only one. The
number has to be odd because etcd needs a majority of them to agree, so two of them are actually worse than one.

If one of the machines you already have doesn't answer, Thyra asks if it was wiped. The default is no, since it
might just be turned off. If you answer yes, it's installed again with the settings it had.

If there are folders in `machineconfig/classes/`, you can pick one or more of these
[classes](machines.md#different-machines) for each new machine. Thyra asks this early because the boot ISO needs the
extensions of the classes.

### 6. Networks in a running cluster

This stage only appears if you use `--advanced` in a cluster that's already running, e.g. to add a VLAN. In a
new cluster, you get the same questions in [stage 9](#9-network-ports).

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

Some things can't be changed in a running cluster, so there are no questions about those. This includes the
subnets for pods and services, IPv6, and the network that Kubernetes and etcd use.

Nothing happens to the machines yet. Thyra lists the steps that remain, and you can read more about them in
[Networks and disks](networks-and-disks.md#existing-clusters).

### 7. Booting the machines

It's time to turn on the machines. Before that, Thyra commits the configuration and builds a boot ISO for each
of them.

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

You can press Enter to use the suggested commit message, or type your own. To take a look at the changes first,
answer `d`.

Thyra reads the repository on your computer, so you don't have to push anything for this to work. Flux does need
the commit though, so if you use Flux you're asked about this in [stage 12](#12-starting-kubernetes) instead.

Each ISO contains a token that belongs to one machine. If you'd rather use a single USB stick for all of them,
add `--shared-iso`.

With the machines booted, they should show up in the terminal one by one. If nothing has happened after two
minutes, Thyra lists what might be wrong.

### 8. Disks

The machines are now running from their boot media, and nothing has been installed yet. This lets us take a look
at the hardware before we decide what to do with it.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["8. Disks"]):::go --> read
  read["Read and show the hardware"] --> tpm{{"Can it encrypt the disks,<br/>if you want that?"}}
  tpm -- no --> err
  tpm -- yes --> one{{"Have you already picked a disk<br/>that this machine has as well?"}}
  one -- "no, with --yes" --> only{{Is there only one NVMe disk?}}
  only -- yes --> first
  only -- no --> err([Error: no disks have been touched]):::stop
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

If the disks should be [encrypted](secure-boot.md#encrypting-the-disks), we need a TPM and Secure Boot. Without them we
stop here, so that you can turn them on in the firmware first.

Your choice of disk is saved in `common/install.yaml` as a rule for which disk to use, instead of the name of the disk.
If possible it goes by the model, so that the same rule works for all machines with the same hardware. This also
means that you're only asked once if your machines are identical. A disk selector from `--install-disk` counts as
a choice too, as long as it matches exactly one disk.

With `--advanced` you can also set aside parts of the disks for your own data, which is explained in
[Partitions](networks-and-disks.md#partitions).

If one of the disks already has something on it, the default is to leave it alone.

### 9. Network ports

Linux likes to give network ports names such as `enp2s0`, which aren't that easy to remember. We can therefore
give them our own names, before we move on to the addresses.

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
  pull -- "Enter: scan again" --> pull
  pull -- n --> rest("What should each of the<br/>remaining ports be called?"):::ask --> static
  static{{Static addresses?}}
  static -- yes --> addr("Which address, gateway, and DNS servers?"):::ask --> adv
  static -- no --> adv{{"First machine of a new cluster,<br/>with --advanced?"}}
  adv -- yes --> nets("Questions about the networks"):::ask --> try
  adv -- no --> try["Try the network for a minute"]
  try -- "no contact, so<br/>it's reverted" --> static
  try -- "it works" --> on(["10. Final questions"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If you have more than one port, it can be hard to tell which one is which. The easiest way to find out is to
pull out a cable and see which port Thyra says it was. Don't worry if it's the one Thyra needs to reach the
machine, it just waits for you to plug it back in.

Thyra looks for changes all the time, though you can press Enter to scan again and see how the ports look right now.
If you're not in the same room as the machine, type `n` to name them from the list instead.

The port that reached Thyra is called `lan` by default. Just like with the disks, you only have to do this once
for machines with the same hardware.

With `--advanced` you're also asked about VLANs and other [networks](networks-and-disks.md#networks), and if you
want to use [IPv6](networks-and-disks.md#ipv6) as well.

The machine then tries out its new network for a minute. If Thyra loses contact, the machine goes back to what
it had and you can try again. If it only uses DHCP there's nothing to try, so this is skipped.

### 10. Final questions

We now know enough about the hardware for Thyra to suggest a few additions.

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

Extensions add drivers and firmware to Talos, e.g. microcode for the CPU. If the machines that need one have a
[class](machines.md#different-machines), Thyra offers to add it there, and asks which one if they have several.
Otherwise it goes in `cluster.yaml` if every machine in a new cluster needs it, or else in the files of the machines
that do. A class that installed machines already have is left alone, since those would have to be reinstalled. The
[hardware watchdog](machines.md#hardware-watchdog) restarts the machine if it freezes. We suggest answering yes
to both.

Lastly, you're asked if you want to wipe the disks. This is the point of no return, so the default is no. Take a
good look at the list, and answer `p` if you want to pick other disks.

If you answer no, the machines are left waiting, and you can run `thyra bootstrap` again to continue.

### 11. Installing Talos

You can now lean back, as the rest mostly takes care of itself.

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
  allow -- no --> err([Error: the registry doesn't answer]):::stop
  allow -- yes --> install["Send each machine its config,<br/>and wait for it to install and reboot"]
  install --> on(["12. Starting Kubernetes"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If your computer can't reach the registry, but you know that the machines can and that the installer is there,
you can continue with `--allow-unreachable-installer`.

### 12. Starting Kubernetes

The machines have restarted, and are now running from their own disks. The only thing missing is Kubernetes,
which first needs etcd to store its state in.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["12. Starting Kubernetes"]):::go --> runs
  runs{{Is etcd already running?}}
  runs -- no --> etcd["Start etcd on the first control plane node,<br/>either empty or from a snapshot"] --> workers
  runs -- yes --> workers["Wait for the workers and Kubernetes"]
  workers --> apply["Apply the files in bootstrap/"] --> flux{{Does Flux need a commit<br/>that isn't pushed yet?}}
  flux -- yes --> push("Push it now?"):::ask
  push -- yes --> key
  push -- no --> later["Leave Flux for the next<br/>thyra bootstrap"] --> ready
  flux -- no --> key{{"Can Flux read the repository<br/>with its SSH key, if it has one?"}}
  key -- yes --> ready
  key -- no --> added("Have you added it?"):::ask
  added -- yes --> key
  added -- no --> later
  ready["Wait for every node to be Ready"] --> done([The cluster is up and running]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

If you're restoring a cluster from a [backup](backup.md#restoring-the-cluster), etcd starts from the snapshot
instead of being empty.

Next, Thyra applies the files in `bootstrap/` in alphabetical order. Each of them is only applied once, and the
cluster keeps track of them in a *ConfigMap* called `thyra-bootstrap` in the `kube-system` namespace.

If everything went well, you should now have a running cluster, and credentials for it in `.thyra/kubeconfig`
and `.thyra/talosconfig`.

## Running it again

If something goes wrong along the way, fix it and run the same command again. Both commands figure out what's
already done, and continue from there.

A machine that was waiting for you to pick a disk is still waiting. If you've restarted it in the meantime, it
just asks again. A machine that already got its file in `machines/` is installed without any more questions.

You can also use `thyra bootstrap` to add more machines later on, though we recommend
[`thyra node add`](machines.md#adding-a-machine) for that. It does the same with fewer steps, and lets you give
the new machine different settings from the others.
