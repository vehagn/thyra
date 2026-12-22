# thyra init and thyra bootstrap, as decision trees

What `thyra init` and `thyra bootstrap` ask and do, step by step. Rounded boxes start and
end a run. Parallelograms are questions. Diamonds are choices thyra makes itself. Boxes
with double edges stop the run with an error.

Every question takes a flag instead (`--name`, `--secure-boot`, `--zot`, ...), and
many read an environment variable too (`thyra init --help`). With `--yes`, or without
a terminal, nothing is asked: each question takes its default, and a flag value that
doesn't pass its check is an error. (Secure Boot or HeimdallOS without `--installer` then
keeps the installer thyra builds in zot here, as the wizard's default does, and Talos 1.15 or later gets a
post-quantum Talos API unless `--pqc=false`.) On a terminal, an answer that doesn't pass is asked
again. Ctrl-C at any question ends the run (exit 130), and changes nothing the question
was about; a second Ctrl-C during a slow step ends it at once. `thyra reset` starts the
repository over.

`--advanced` asks, too, what is otherwise written with defaults: the
versions and architecture after the CNI, and the machines' NTP servers, install disk,
workloads on control planes and the CA's key type after tuppr.

## thyra init

`thyra bootstrap` starts with these same steps.

```mermaid
flowchart TD
  start([thyra init]) --> isrepo{Is the folder<br/>a git checkout?}
  isrepo -- "no, with --clone" --> clone[git clone]
  isrepo -- no --> gitinit[git init]
  isrepo -- yes --> br
  clone --> br
  gitinit --> br{--branch?}
  br -- "none, or the one checked out" --> ctx
  br -- exists --> sw[git switch] --> ctx
  br -- "missing, with --new-branch" --> swc[git switch -c] --> ctx
  br -- missing --> errbr[[error: --new-branch creates it]]

  ctx{.thyra/context.yaml?}
  ctx -- "yes: kept<br/>(--thyra-url, ... warned as changing nothing)" --> scaf
  ctx -- no --> url[/Where machines reach Thyra<br/>default https://this machine:8443/]
  url -- "not https://host:port" --> url
  url --> wctx[write .thyra/context.yaml,<br/>git-ignore .thyra/]
  wctx --> scaf

  scaf{machineconfig/cluster.yaml?}
  scaf -- "valid: kept<br/>(--name, --zot, ... warned as changing nothing)" --> sec
  scaf -- "there, but broken" --> errscaf[[error: fix it first]]
  scaf -- no --> name[/The cluster's name<br/>default: the folder's/]
  name -- "not a-z, 0-9, -" --> name
  name --> dist[/Which distribution? 1. heimdallos default, 2. talos<br/>a number or a name; heimdallos: its own version and extensions release/]
  dist -- "neither" --> dist
  dist --> cni[/Which CNI? 1. cilium default, 2. flannel<br/>cilium: a Job Talos applies installs it, no kube-proxy/]
  cni --> addr[/How do the machines get their addresses? 1. dhcp default, 2. static<br/>static: bootstrap asks each one as it enrols/]
  addr --> adv1{--advanced?}
  adv1 -- no --> sb
  adv1 -- yes --> advv[/Talos version, extensions release HeimdallOS,<br/>Kubernetes version, 1. amd64 or 2. arm64<br/>versions with or without v/]
  advv -- "not a release" --> advv
  advv --> sb[/Secure Boot with your own keys? y/N/]
  sb --> pqcv{Talos 1.15 or later,<br/>and no Talos bundle yet?}
  pqcv -- no --> hasz
  pqcv -- yes --> pqq[/A post-quantum Talos API? Y/n<br/>its CA and certificates ML-DSA-65/]
  pqq --> hasz{zot in .thyra,<br/>or --zot?}
  hasz -- yes --> inst
  hasz -- no --> zq[/Run a registry cache, zot?<br/>default: yes with Secure Boot or HeimdallOS/]
  zq -- no --> inst
  zq -- yes --> zw[/Where the machines reach it:<br/>here, or host:port/]
  zw -- bad host or port --> zw
  zw --> inst

  inst{Secure Boot or HeimdallOS,<br/>and no --installer?}
  inst -- no --> instset
  inst -- yes --> repo[/Installer repository, no tag<br/>default zot/talos/installer with a cache,<br/>zot/heimdallos/installer for HeimdallOS/]
  repo -- "a tag, a scheme, not a repository" --> repo
  repo --> instset

  instset{Which installer?}
  instset -- "none: the Image Factory's" --> flux
  instset -- "in zot" --> inzot[thyra pushes with zot's admin login,<br/>the machines pull with theirs] --> flux
  instset -- "another registry" --> priv[/Is it private? Login for the machines?/]
  priv -- yes --> login[/User and read-only token<br/>.thyra/registry-auth.yaml/] --> pushchk
  priv -- no --> pushchk[check that you can push;<br/>warn if not]
  pushchk --> flux

  flux{Is the repository's<br/>remote URL known?}
  flux -- no --> tq
  flux -- yes --> fq[/Flux Operator and a FluxInstance? y/N/]
  fq --> tq[/tuppr for Talos and Kubernetes upgrades? Y/n/]
  tq --> adv2{--advanced?}
  adv2 -- no --> write
  adv2 -- yes --> advm[/NTP servers, comma-separated<br/>Install disk, a Talos CEL disk selector<br/>Control planes run workloads? Y/n<br/>CA key type: 1. ecdsa-p384, 2. ecdsa-p256, if no CA yet/]
  advm -- "not a host or IP; a selector Talos refuses" --> advm
  advm --> write[write machineconfig/: cluster.yaml, common/,<br/>controlplane/, worker/, machines/;<br/>bootstrap/ for Cilium and Flux; tuppr's; zot's config and<br/>common/registry-cache.yaml]
  write --> sec

  sec[secrets in .thyra, each only if missing:<br/>Talos bundle, post-quantum if asked;<br/>admin token; private CA, P-384 or --key-type,<br/>and Thyra's certificate; Secure Boot keys]
  sec --> next([Next: edit machineconfig/ for your hardware,<br/>then thyra bootstrap])
```

## thyra bootstrap

```mermaid
flowchart TD
  b0([thyra bootstrap]) --> init[the thyra init tree above]
  init --> fresh{Did init just write machineconfig/,<br/>on a terminal?}
  fresh -- yes --> goon[/Go on with the bootstrap?<br/>or edit machineconfig/ first/]
  goon -- no --> later([stop: run thyra bootstrap again when ready])
  goon -- yes --> nodes
  fresh -- "no: it was all there" --> review[/show the settings found;<br/>go on with these? on a terminal/]
  review -- no --> edit([stop: edit cluster.yaml or context.yaml])
  review -- yes --> nodes
  nodes[/How many machines, or their names; with machines<br/>in git: how many more<br/>--nodes; default 1, else none/]
  nodes -- "not 1 to 64, or a bad or repeated name" --> nodes
  nodes --> rolec{New machines, fewer than 3 control<br/>planes, and more than one machine in all?}
  rolec -- "no: the lone machine is a control plane,<br/>a fourth or later one a worker" --> roles
  rolec -- yes --> roleq[/Control planes in all, counting machines you add later<br/>--controlplanes; default 3 from three machines on, else 1/]
  roleq -- "even, or fewer than there are" --> roleq
  roleq --> roles[say each new machine's role:<br/>it keeps it until it is reinstalled]
  roles --> preview
  preview[/show the files the commit holds;<br/>commit it? d shows the diff/]
  preview -- no --> stopc[[stop: the changes stay staged]]
  preview -- yes --> commit
  commit[commit of machineconfig/, bootstrap/, clusters/<br/>and infrastructure/tuppr/]
  commit --> pushq[/Push it to origin now? y/N<br/>--yes pushes; --no-push or no remote: no/]
  pushq --> zot{zot?}
  zot -- here --> zup[start it, or keep the one running]
  zot -- elsewhere --> zchk[check that it answers; warn if not]
  zot -- none --> own
  zup --> own
  zchk --> own
  own{Your own installer?}
  own -- "no, plain schematic" --> isos
  own -- "no, with extensions or kernel args" --> fac[register each schematic<br/>with the Image Factory] --> isos
  own -- yes --> there{Does its registry have each schematic's installer<br/>installer/schematic id:version?}
  there -- yes --> isos
  there -- no --> build[build the missing ones with the distribution's imager,<br/>signed with Secure Boot, and push them] --> isos
  there -- "can't reach the registry" --> unr{--allow-unreachable-installer?}
  unr -- no --> errinst[[error: the machines install from it]]
  unr -- "yes: only the machines reach it" --> warninst[warn: it must be there already] --> isos
  isos{Machines not in machines/ yet?}
  isos -- none --> thyra
  isos -- some --> iso[boot ISO per machine, or one with --shared-iso;<br/>an ISO that is there is kept] --> thyra
  thyra{Does Thyra answer<br/>at its URL already?}
  thyra -- yes --> useit[use it: a thyra serve<br/>in this checkout holds the secrets]
  thyra -- no --> runit[run Thyra in this process,<br/>holding the secrets]
  useit --> enrol
  runit --> enrol
  enrol{Any machines left to enrol?}
  enrol -- no --> install
  enrol -- yes --> wait[you flash and boot them; wait for each<br/>to ask with its token, up to --timeout]
  wait -- timeout --> errt[[error: a rerun goes on waiting]]
  wait --> add[machines/name.yaml for each, with its role;<br/>endpoint = the first control plane;<br/>commit; push? as above]
  add --> install
  install[machines fetch their configs,<br/>install and reboot; wait for Talos]
  install --> hw["each machine this run enrolled: its hardware, read over the cluster's certificates<br/>(Talos opens no API before it has a config):<br/>system, CPU, memory, Secure Boot, disks and the one it installed on, links"]
  hw --> dk{install selector picks exactly<br/>the disk Talos took?}
  dk -- "no, on a terminal" --> dkp[/Which disk should Talos install on? a number, default the one it took<br/>selector by model, else bus path, into common/install.yaml;<br/>another disk: reset and re-enrol to move it/]
  dkp --> lk
  dk -- "no, --yes" --> dky[selector for the disk it took] --> lk
  dk -- "yes, or hardware unreadable (warning)" --> lk{common/links.yaml?}
  lk -- no, on a terminal --> lkn[/a name per link, lan for the one that reached Thyra<br/>LinkAliasConfig by bus path into common/links.yaml/]
  lk -- yes --> lkm[the machine's links get those names by bus path]
  lkn --> ext
  lkm --> ext{extensions the hardware wants<br/>and the schematic lacks?}
  ext -- yes, on a terminal --> exta[/Add them? default yes; every machine of a new cluster wants it: cluster.yaml,<br/>else only those machines: Machine spec.extensions;<br/>installers built/]
  ext -- no --> wd
  exta --> wd{common/watchdog.yaml?}
  wd -- no, on a terminal --> wda[/Use the hardware watchdog? default yes/]
  wd -- yes --> st
  wda --> st{spec.network.addresses<br/>static?}
  st -- yes --> sta[/each machine: its address/prefix, gateway, DNS<br/>defaults: its DHCP lease, read over the certificates;<br/>asked again until valid; into its Machine/]
  sta --> hwc
  st -- no --> hwc[commit of what changed;<br/>Thyra here rolls it out once Kubernetes runs]
  hwc --> etcdq{etcd bootstrapped?}
  etcdq -- no --> eb[etcd bootstrap] --> k8s
  etcdq -- yes --> k8s
  k8s[wait until Kubernetes answers with every node;<br/>Flux's pull secret if needed] --> boot
  boot[apply bootstrap/ once, in name order: Cilium, Flux;<br/>wait for their Jobs; skip files kube-system/thyra-bootstrap names] --> fluxp
  fluxp{Flux's file: has origin<br/>this commit?}
  fluxp -- "yes, or no Flux" --> ready
  fluxp -- no --> fpush[/Push it now? Y/n<br/>--yes pushes; --no-push: no/]
  fpush -- yes --> ready
  fpush -- no --> fwait[Flux waits: push, then run<br/>thyra bootstrap again] --> ready
  ready[wait for every node Ready; write .thyra/talosconfig and kubeconfig] --> syn[wait until Thyra here has rolled out<br/>the hardware step's commit] --> lock
  k8s --> lock[stop Thyra, if this process ran it] --> done([cluster up, with next steps])
```

## A second run

Both commands keep what is there and do what is missing. A second `thyra init` asks
nothing and writes nothing new. A second `thyra bootstrap` asks how many more machines there
are (none, unless you say so). Without any it commits nothing new, keeps the ISOs, finds every
machine in `machines/` and etcd bootstrapped, and ends after checking that Kubernetes answers.
With some, by number, by name or in `--nodes`, it enrols only those.
