# thyra init and thyra bootstrap, as decision trees

What `thyra init` and `thyra bootstrap` ask and do. We start with both of them at a glance, and then
look at one stage at a time.

## Overview

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  init([thyra init]):::go --> s1["<b>1. The folder</b><br/>a git checkout, on the right branch"]
  s1 --> s2["<b>2. What is there already</b><br/>keep what an earlier run left, or start over"]
  s2 -- "nothing yet, or start over" --> s3("<b>3. The questions</b><br/>cluster, network, security, images,<br/>and add-ons"):::ask
  s2 -- "keep the settings" --> s4
  s3 -- "yes to all the settings" --> s4["<b>4. Files and keys</b><br/>on this computer only, so far"]
  s4 --> boot([thyra bootstrap does 1 to 4 first, and goes on]):::go
  boot --> s5("<b>5. Which machines</b><br/>how many, and how many control planes"):::ask
  s5 -- "--advanced, and<br/>the cluster runs" --> s6("<b>6. Networks for a cluster that already runs</b><br/>VLANs, bridges, and a storage network"):::ask
  s5 --> s7
  s6 -- "new machines too" --> s7("<b>7. Commit and boot</b><br/>the machines start from their boot media"):::ask
  s6 --> sync([Next: thyra sync]):::go
  s7 -- "each new machine" --> s8("<b>8. Disks</b><br/>where to install, and volumes"):::ask
  s7 -- "no new machines" --> s12
  s8 --> s9("<b>9. Network ports</b><br/>their names, and the machine's address"):::ask
  s9 -- "the next machine" --> s8
  s9 --> s10("<b>10. The last questions</b><br/>extensions, watchdog, and the wipe"):::ask
  s10 -- "yes to the wipe" --> s11["<b>11. Install</b><br/>Talos goes on the disks"]
  s11 --> s12["<b>12. etcd and Kubernetes</b><br/>then Cilium and Flux from bootstrap/"]
  s12 --> up([The cluster is up]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

Green boxes are questions for you. In the overview, they're the stages that have some when you set up
a new cluster. We write none of its files before your yes at the end of stage 3, and touch no disk
before your yes in stage 10.

[1. The folder](#1-the-folder) ·
[2. What is there already](#2-what-is-there-already) ·
[3. The questions](#3-the-questions) ·
[4. Files and keys](#4-files-and-keys) ·
[5. Which machines](#5-which-machines) ·
[6. Networks for a cluster that already runs](#6-networks-for-a-cluster-that-already-runs) ·
[7. Commit and boot](#7-commit-and-boot) ·
[8. Disks](#8-disks) ·
[9. Network ports](#9-network-ports) ·
[10. The last questions](#10-the-last-questions) ·
[11. Install](#11-install) ·
[12. etcd and Kubernetes](#12-etcd-and-kubernetes)

In the trees below, boxes with a point on each side are what we look up ourselves, and a red box is
where a run stops. The dark ones have the number of the stage that you're in, or that comes next.

Every question takes a flag instead (`--name`, `--secure-boot`, `--zot`, ...), and
many read an environment variable too (`thyra init --help`). With `--yes`, or without
a terminal, nothing is asked: each question takes its default, and a flag value that
doesn't pass its check is an error. The disks are never guessed: `--yes` stops
where an install selector doesn't pick exactly one, and without a terminal and `--yes` none
is wiped. On a terminal, an answer that doesn't pass is asked
again. Ctrl-C at any question ends the run (exit 130), and changes nothing the question
was about. A second Ctrl-C during a slow step ends it at once.

## thyra init

`thyra bootstrap` starts with these same steps.

### 1. The folder

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  start([thyra init]):::go --> repo{{Is the folder a git checkout?}}
  repo -- yes --> branch
  repo -- no --> new["git init,<br/>or git clone with --clone"] --> branch{{Does the branch in --branch exist?}}
  branch -- "yes, or none given" --> on(["2. What is there already"]):::go
  branch -- "no, with --new-branch" --> make[Create it] --> on
  branch -- no --> err([Error: add --new-branch]):::stop
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

### 2. What is there already

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["2. What is there already"]):::go --> here
  here{{Is there a machineconfig/cluster.yaml?}}
  here -- no --> ask(["3. The questions"]):::go
  here -- yes --> keep("Here are the settings:<br/>keep them, or start over?"):::ask
  here -- "yes, but it's broken" --> broken("Here is what's wrong:<br/>stop, or start over?"):::ask
  broken -- stop --> fix([Error: fix it first]):::stop
  broken -- start over --> keys
  keep -- start over --> keys("Keep the keys?"):::ask
  keep -- keep --> has{{Are the keys here too?}}
  keys --> known{{Are there machines in machines/?}}
  known -- no --> aside
  known -- yes --> sure("Start over?"):::ask
  sure -- no --> same([Stopped: nothing has changed]):::stop
  sure -- yes --> aside["Move it all to .thyra.reset-time/"] --> ask
  has -- yes --> files(["4. Files and keys"]):::go
  has -- "no, e.g. in a clone" --> fresh("Make new keys?"):::ask
  fresh -- yes --> files
  fresh -- no --> copy([Stopped: copy .thyra/ here,<br/>or thyra restore a backup]):::stop
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- To keep the settings is the default. Flags such as `--name` and `--zot` then change nothing, and we
  warn about that.
- To keep the keys is the default too. With new ones, a cluster that still runs is out of reach,
  firmware boots nothing signed with them until they're enrolled, and the boot media that you have
  stop working.
- "Start over?" is no by default, since those machines may still run the cluster. It wipes no
  machine. `thyra node reset` does, while Thyra still knows it.
- What moves to `.thyra.reset-<time>/` is `.thyra/` except for the keys, `machineconfig/`,
  `bootstrap/`, and what init wrote for Flux. zot is stopped first. `thyra reset --scaffold` does the
  same as a command.
- "Make new keys?" is no by default, since we couldn't reach the machines in git with them.

### 3. The questions

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["3. The questions"]):::go --> name
  name("What should the cluster be called?"):::ask --> dist("Which distribution?"):::ask
  dist --> addr("How should the machines<br/>get their addresses?"):::ask
  addr --> url("Which address can the machines<br/>reach Thyra at?"):::ask
  url --> cni("Which CNI?"):::ask
  cni --> sb("Use Secure Boot with your own keys?"):::ask
  sb --> zot("Where should the registry cache, zot, run?"):::ask
  zot --> own{{"Do we build the installer,<br/>with no zot to keep it in?"}}
  own -- yes --> repo("Which repository should it go to?<br/>Is that private?"):::ask --> flux
  own -- no --> flux("Add the Flux Operator?"):::ask
  flux -- "yes, without a remote" --> remote("Where can Flux pull from?"):::ask --> tuppr
  flux --> tuppr("Let tuppr upgrade Talos and Kubernetes?"):::ask
  tuppr --> all("All the settings. Use them?"):::ask
  all -- yes --> files(["4. Files and keys"]):::go
  all -- "no: your answers<br/>are the defaults now" --> again(["3. The questions, again"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

`--advanced` asks for more in each part, and has one more part, about the machines:

| Part | Question | Default |
| --- | --- | --- |
| Cluster | What should the cluster be called? (a-z, 0-9, and -) | the folder's name |
| | Which distribution? 1. `heimdallos`, 2. `talos` | `heimdallos` |
| | `--advanced`: the version of the distribution, its extensions, and Kubernetes, and amd64 or arm64 if there are both | the latest that we know |
| Network | How should the machines get their addresses? 1. `dhcp`, 2. `static` (bootstrap then asks for each one before it installs) | `dhcp` |
| | Which address can the machines reach Thyra at? Not asked if `.thyra/context.yaml` has it | `https://<this machine>:8443` |
| | `--advanced`: NTP servers | `time.cloudflare.com` |
| | Which CNI? 1. `cilium` (from `bootstrap/`, without kube-proxy), 2. `flannel` | `cilium` |
| | `--advanced`, with Cilium: encrypt the traffic between pods on different machines? | no |
| Security | Use Secure Boot with your own keys? | no |
| | `--advanced`: post-quantum certificates for the Talos API? | yes from Talos 1.15 on |
| | `--advanced`: the key type of the private CA | P-384 |
| Images | Where should the registry cache, zot, run? 1. here, 2. elsewhere, 3. none. Not asked if `.thyra/` has one | here with Secure Boot or HeimdallOS, else none |
| | Which repository should the installer go to, and is it private? Only for an installer of our own without zot. With `--advanced` also with zot | in zot |
| Machines | `--advanced`: the install disk. 1. pick it from each machine's own disks at bootstrap, 2. a Talos disk selector | pick it |
| | `--advanced`: let control planes run ordinary pods too? | yes |
| Add-ons | Add the Flux Operator? | no |
| | Where can Flux pull the repository from? Only if it has no remote | |
| | Let tuppr upgrade Talos and Kubernetes? | yes with Flux, which installs it, else no |

Then you see all the settings, before anything is written. With n you go through the questions again,
and what you answered is the default, so one mistake doesn't cost you the rest.

### 4. Files and keys

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["4. Files and keys"]):::go --> new
  new{{Are the settings new?}}
  new -- no --> keys
  new -- yes --> write["Write the settings, machineconfig/,<br/>and what each module adds"] --> other{{Is the installer in another registry?}}
  other -- yes --> login("Which login can the machines pull it with?"):::ask --> push["Check that you can push there"] --> keys
  other -- no --> keys["Make the keys that are missing in .thyra/"]
  keys --> adv{{--advanced?}}
  adv -- yes --> more("Set up VLANs, bridges for VMs,<br/>or a storage network?<br/>Set up partitions for your own data?"):::ask --> done
  adv -- no --> done([Next: thyra bootstrap]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- The settings go in `.thyra/context.yaml`, and git ignores `.thyra/`. `machineconfig/` gets
  `cluster.yaml`, `common/`, `controlplane/`, `worker/`, and `machines/`. A module adds e.g.
  `bootstrap/` for Cilium and Flux, or zot's config with `common/registry-cache.yaml`.
- The machines' login is a user name and a read-only token, in `.thyra/registry-auth.yaml`. You only
  need it if the registry is private.
- The keys are the Talos bundle, the admin token, the private CA with Thyra's certificate, and the
  Secure Boot keys. Those that are there already stay as they are.
- A clone has no `.thyra/context.yaml`, so we ask which address the machines can reach Thyra at there
  as well.
- With a yes to VLANs or partitions, `thyra bootstrap` asks about them once it has read the hardware.

## thyra bootstrap

### 5. Which machines

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  start([thyra bootstrap]):::go --> tools{{"Do podman or Docker, and git, work?"}}
  tools -- no --> err([Error: what is missing]):::stop
  tools -- yes --> init["thyra init, stages 1 to 4"] --> new{{Are the settings new?}}
  new -- yes --> begin("Start the bootstrap?"):::ask
  begin -- no --> later([Stopped: run it again when you're ready]):::stop
  begin -- yes --> left
  new -- no --> left{{Did an earlier run leave machines waiting?}}
  left -- yes --> cont("Continue with them?"):::ask --> many
  left -- no --> many("How many machines?"):::ask
  many --> choice{{"Is the number of control planes open?"}}
  choice -- yes --> cps("How many control planes?"):::ask --> alive
  choice -- no --> alive{{Does every installed machine answer?}}
  alive -- no --> wiped("Was it wiped?"):::ask --> adv
  alive -- yes --> adv{{"--advanced, and a cluster that runs?"}}
  adv -- no --> on(["7. Commit and boot"]):::go
  adv -- yes --> nets(["6. Networks for a cluster that already runs"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- How many machines: 1 by default. With machines there already, it's how many more, and none by
  default. You can also give names, here or in `--nodes`. With
  `--restore-etcd`, it's the machines that the cluster had.
- A machine from an earlier run whose disks aren't settled still waits. Without "Continue with them?",
  it asks again when you turn it off and on.
- How many control planes: 3 by default from three machines on, else 1, and always an odd number. We
  only ask with fewer than three of them and more than one machine. A lone machine is a control plane,
  and from the fourth on they're workers. A machine keeps its role until it's installed again.
- "Was it wiped?" is no by default, since it may just be turned off. With `--restore-etcd` it's yes.
  A wiped machine is installed again, with what its file says.

### 6. Networks for a cluster that already runs

This stage only comes with `--advanced`, or if you asked for it in `thyra init`, and when `common/`
doesn't have networks yet. A new cluster gets the same questions under [9. Network ports](#9-network-ports).

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["6. Networks for a cluster that already runs"]):::go --> want
  want("Set up VLANs, bridges for VMs,<br/>or a storage network?"):::ask
  want -- no --> on(["7. Commit and boot"]):::go
  want -- yes --> read["Read each machine's ports and addresses"]
  read -- "one doesn't answer" --> err([Error: nothing has changed]):::stop
  read --> nets("The questions about networks,<br/>and each machine's address on each"):::ask
  nets --> commit("Commit message?"):::ask --> say["Say what is left to do"] --> new{{New machines too?}}
  new -- yes --> on
  new -- no --> sync([Next: thyra sync]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

The questions leave out what can't change any more: the subnets for pods and services, and the network
of Kubernetes and etcd. The endpoint stays as it is, and `controlplane/issuer.yaml` keeps the pods'
tokens valid. What's left to do is Cilium's values, `thyra sync`, and then the shared address as the
endpoint. [networks-and-disks.md](networks-and-disks.md) has the steps.

### 7. Commit and boot

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["7. Commit and boot"]):::go --> try
  try["Render a config for each new machine"] -- "a mistake in it" --> err([Error: fix it]):::stop
  try --> msg("Commit message?"):::ask
  msg -- "n: stop" --> staged([Stopped: the changes stay staged]):::stop
  msg --> last{{Is this the last commit?}}
  last -- yes --> push("Push to origin?"):::ask --> zot
  last -- "no: we ask after that one" --> zot["Start zot, or check that it answers"]
  zot --> iso["Build the boot ISOs that are missing"] --> thyra["Run Thyra here, or use the one<br/>that answers at its URL"]
  thyra --> wait["Wait for each machine to boot and ask"]
  wait -- "time is up" --> out([Error: a new run keeps waiting]):::stop
  wait --> on(["8. Disks"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- The commit has `machineconfig/`, `bootstrap/`, `clusters/`, and the modules' folders in
  `infrastructure/`. Enter takes the message we suggest, and d shows the diff.
- We ask once whether to push, after the last commit or before Flux starts, and the default is no.
  `--yes` pushes, and `--no-push` doesn't.
- Each machine gets a boot ISO of its own, or they share one with `--shared-iso`. An ISO that's there
  is kept.
- A machine has `--timeout` to ask for its config, with its own token. If one stops because of an old
  install on a disk, we say so, and after two minutes we say why one may be silent.

### 8. Disks

From here until the wipe, each machine runs from its boot medium with a config that matches no disk.
We read its hardware over the Talos API: CPU, memory, Secure Boot, disks and what's on them, and
network ports.

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["8. Disks"]):::go --> read
  read["Read the machine's hardware, and show it"] --> one{{Does the selector pick exactly one disk?}}
  one -- "no, with --yes" --> err([Error: no disk has been touched]):::stop
  one -- no --> disk("Install on which disk?"):::ask --> first
  one -- yes --> first{{"--advanced, and the first machine<br/>of a new cluster?"}}
  first -- yes --> vols("How much of it should Talos use?<br/>Add a volume?"):::ask --> room
  first -- no --> room{{Is there room for each volume?}}
  room -- yes --> on(["9. Network ports"]):::go
  room -- "its disk has something on it" --> wipe("Wipe it as well?"):::ask --> room
  room -- no --> without("Continue without it on this machine?"):::ask
  without -- yes --> room
  without -- no --> stop([Stopped: no disk has been touched]):::stop
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- The disk you pick becomes a selector in `common/install.yaml`, by model if that's enough, else by
  where it's connected. If a machine differs from the others, it goes in that machine's file.
- With `--advanced`, or if you asked for it in `thyra init`: Enter gives Talos the whole disk. A
  volume has a name, a disk, a size, and a filesystem or `raw`, and goes in `common/volumes.yaml`.
- "Wipe it as well?" is no by default.

### 9. Network ports

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["9. Network ports"]):::go --> named
  named{{Do the ports have names already?}}
  named -- yes --> static
  named -- no --> list["List the ports, the one<br/>that reached Thyra first"] --> pull("Pull a cable out, or plug one in"):::ask
  pull -- "a port changed" --> name("What should that port be called?"):::ask
  name -- "more ports" --> pull
  name --> static
  pull -- Enter --> rest("What should each of the others be called?"):::ask --> static
  static{{Static addresses?}}
  static -- yes --> addr("Which address, gateway, and DNS servers?"):::ask --> adv
  static -- no --> adv{{"--advanced, and the first machine<br/>of a new cluster?"}}
  adv -- yes --> nets("The questions about networks"):::ask --> try
  adv -- no --> try["The machine tries its network for a minute"]
  try -- "we can't reach it:<br/>it goes back" --> static
  try -- "we can reach it" --> on(["10. The last questions"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- If you pull the cable that the machine reaches Thyra by, we wait until it's back in.
- Enter calls the port that reached Thyra `lan`, and leaves the others with Talos's name. The names go
  in `common/links.yaml`, by where each port is connected, so the next machines get them without a
  question.
- A static address has its lease from DHCP as the default, and goes in the machine's file.
- The questions about networks: if VMs can join `lan`, who uses the other ports and with which subnet,
  VLANs, the network of Kubernetes and etcd, the address of the Kubernetes API, and the subnets for
  pods and services. They go in `common/networks.yaml`, `controlplane/etcd.yaml` and `vip.yaml`, the
  endpoint, and Cilium's values. Each machine is then asked for its address on each network.
- Only a machine with more than DHCP on every port has to try its network.

### 10. The last questions

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["10. The last questions"]):::go --> ext
  ext{{"Does the hardware want extensions<br/>that aren't there?"}}
  ext -- yes --> add("Add them?"):::ask --> dog
  ext -- no --> dog{{Is there a hardware watchdog,<br/>in a new cluster?}}
  dog -- yes --> use("Use the hardware watchdog?"):::ask --> wipe
  dog -- no --> wipe("These disks will be wiped. Wipe them?"):::ask
  wipe -- "p: others" --> pick("Which disks?"):::ask --> wipe
  wipe -- no --> stop([Stopped: no disk has been touched]):::stop
  wipe -- yes --> write["Write machines/name.yaml for each"] --> msg("Commit message?<br/>Push to origin?"):::ask --> on(["11. Install"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- The extensions and the watchdog are yes by default. If every machine of a new cluster wants an
  extension, it goes in `cluster.yaml`, else in the files of those machines.
- "Wipe them?" is no by default, and has one line for each disk. `--yes` says yes. After a no, the next
  run continues with the same machines.
- The endpoint is the first control plane, unless you gave it an address. A new cluster with Flux isn't
  pushed here, since we ask before Flux starts.

### 11. Install

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["11. Install"]):::go --> own
  own{{Do we build the installer?}}
  own -- "no: the Image Factory does" --> reg["Register each schematic there"] --> install
  own -- yes --> has{{Does its registry have it?}}
  has -- yes --> install
  has -- no --> build["Build, sign, and push it"] --> install
  has -- "we can't reach it" --> allow{{--allow-unreachable-installer?}}
  allow -- no --> err([Error: the machines install from it]):::stop
  allow -- yes --> install["Give each machine its real config.<br/>It installs, and restarts from its disk"]
  install --> on(["12. etcd and Kubernetes"]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

We wait until the control planes run from their disks and have their volumes. With
`--allow-unreachable-installer`, the installer has to be in the registry already.

### 12. etcd and Kubernetes

```mermaid
%%{init: {"theme": "base", "flowchart": {"curve": "monotoneY", "nodeSpacing": 36, "rankSpacing": 38, "wrappingWidth": 320}, "themeVariables": {"primaryColor": "#f6f3ea", "primaryBorderColor": "#a39c89", "primaryTextColor": "#2e2c27", "lineColor": "#857d69", "edgeLabelBackground": "#f6f3ea", "clusterBkg": "#fbfaf5", "clusterBorder": "#d8d2c2", "titleColor": "#6b6555"}}}%%
flowchart TD
  this(["12. etcd and Kubernetes"]):::go --> runs
  runs{{Does etcd run already?}}
  runs -- no --> etcd["Start it on the first control plane,<br/>empty or from a snapshot"] --> workers
  runs -- yes --> workers["Wait for the workers, and for Kubernetes"]
  workers --> apply["Apply bootstrap/ once: Cilium, Flux"] --> flux{{Is there a Flux that waits<br/>for a commit we haven't pushed?}}
  flux -- yes --> push("Push it now?"):::ask
  push -- yes --> ready
  push -- no --> later["Flux waits: push, and run<br/>thyra bootstrap again"] --> ready
  flux -- no --> ready["Wait until every node is Ready"] --> done([The cluster is up]):::go
  classDef ask fill:#dde7d3,stroke:#6d8558,color:#26321c
  classDef stop fill:#f2d9cc,stroke:#b4623f,color:#4d2212
  classDef go fill:#45423a,stroke:#857d69,color:#f6f3ea
  linkStyle default stroke:#857d69,stroke-width:2px
```

- The snapshot is the one in `--restore-etcd`, see [backup.md](backup.md).
- The workers come after etcd, since a control plane signs their certificates.
- The files in `bootstrap/` are applied in order of name, each only once. `thyra-bootstrap` in
  `kube-system` has the names of those that are done.
- In the end, etcd runs on every control plane, and `.thyra/` has a `talosconfig` and a `kubeconfig`.
  If this run started Thyra, it stops it.

## A second run

Both commands show the existing settings, and ask if you want to keep them, before they do what's
missing. A second `thyra init` writes nothing new. A second `thyra bootstrap` asks how many more
machines there are (none by default). Without any, nothing new is committed, the ISOs are kept,
and since every machine is in `machines/` and etcd is already running, it ends after checking that
Kubernetes answers. If there are more, by number, by name, or in `--nodes`, only those are
enrolled. In a running cluster, `thyra node add <name>` does that without the rest, and also asks if
the machine should get [other settings](machines.md#different-machines) than the ones that are there.

If a run was interrupted, the next one continues where it stopped. A machine whose disk wasn't
picked has no file in `machines/` yet. It still waits, or asks again when you turn it off and on,
and we read its hardware and ask about it once more. One with a file there has no questions left,
so it gets its real config and installs. Only a machine that has been reset since
(`thyra node reset`) is asked about again, though it keeps what its file says.
