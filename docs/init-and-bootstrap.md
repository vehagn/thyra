# thyra init and thyra bootstrap, as decision trees

What `thyra init` and `thyra bootstrap` ask and do, step by step. Rounded boxes start and
end a run. Parallelograms are questions, and diamonds are choices we make for you. Boxes with
double edges stop the run with an error.

Every question takes a flag instead (`--name`, `--secure-boot`, `--zot`, ...), and
many read an environment variable too (`thyra init --help`). Starting over, where a cluster is
set up already, has a command instead: `thyra reset --scaffold`. With `--yes`, or without
a terminal, nothing is asked: each question takes its default, and a flag value that
doesn't pass its check is an error. (Secure Boot or HeimdallOS without `--installer` then
keeps the installer thyra builds in zot here, as the wizard's default does, and Talos 1.15 or later gets a
post-quantum Talos API unless `--pqc=false`.) The disks are never guessed: `--yes` stops
where an install selector doesn't pick exactly one, and without a terminal and `--yes` none
is wiped. On a terminal, an answer that doesn't pass is asked
again. Ctrl-C at any question ends the run (exit 130), and changes nothing the question
was about; a second Ctrl-C during a slow step ends it at once.

`--advanced` asks, too, what is otherwise written with defaults: the
versions and architecture after the CNI, and the machines' NTP servers, install disk,
workloads on control planes and the CA's key type after tuppr. `thyra bootstrap` then asks
about partitions and the networks, once the first machine has booted.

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
  br -- "none, or the one checked out" --> scaf
  br -- exists --> sw[git switch] --> scaf
  br -- "missing, with --new-branch" --> swc[git switch -c] --> scaf
  br -- missing --> errbr[[error: add --new-branch to create it]]

  scaf{machineconfig/cluster.yaml?}
  scaf -- no --> ctx
  scaf -- yes --> keep[/show the settings found: 1. keep them default, 2. start over/]
  scaf -- "there, but broken" --> broke[/say what is wrong: 1. stop default, 2. start over/]
  broke -- stop --> errscaf[[error: fix it first]]
  keep -- keep --> haskeys
  keep -- start over --> keysq
  broke -- start over --> keysq
  keysq[/Keep the keys in .thyra/? Y/n<br/>it says first what new ones mean: a cluster that runs is out of reach,<br/>firmware boots nothing signed with them until they are enrolled,<br/>boot media written so far stop working/]
  keysq --> known{Machines in machines/?}
  known -- none --> aside
  known -- "yes: they may still run the cluster" --> sure[/Start over? y/N<br/>it wipes no machine; thyra node reset does,<br/>while thyra still knows it/]
  sure -- no --> errsure[[stopped, and nothing has changed]]
  sure -- yes --> aside
  aside[stop zot, and move what is here to .thyra.reset-time/:<br/>.thyra/ but for the keys, machineconfig/, bootstrap/,<br/>and what init wrote for Flux] --> ctx

  haskeys{No keys in .thyra/ for the<br/>machines in git? e.g. a clone}
  haskeys -- "they are here" --> ctx
  haskeys -- "none" --> newk[/Make new keys? y/N<br/>we could not reach those machines with them/]
  newk -- no --> errkeys[[stopped: copy .thyra/ here from the<br/>other computer, or thyra restore a backup]]
  newk -- yes --> ctx

  ctx{.thyra/context.yaml?}
  ctx -- "yes: kept<br/>(--thyra-url, ... warned as changing nothing)" --> new
  ctx -- no --> url[/Which address can the machines reach Thyra at?<br/>default https://this machine:8443/]
  url -- "not https://host:port" --> url
  url --> wctx[write .thyra/context.yaml,<br/>git-ignore .thyra/]
  wctx --> new

  new{A new cluster?}
  new -- "no: its settings were kept<br/>(--name, --zot, ... warned as changing nothing)" --> sec
  new -- yes --> name[/What should the cluster be called?<br/>default: the folder's name/]
  name -- "not a-z, 0-9, -" --> name
  name --> dist[/Which distribution? 1. heimdallos default, 2. talos<br/>a number or a name; heimdallos: its own version and extensions release/]
  dist -- "neither" --> dist
  dist --> cni[/Which CNI? 1. cilium default, 2. flannel<br/>cilium: bootstrap/ installs it, no kube-proxy/]
  cni --> addr[/How should the machines get their addresses? 1. dhcp default, 2. static<br/>static: bootstrap asks each one before it installs/]
  addr --> adv1{--advanced?}
  adv1 -- no --> sb
  adv1 -- yes --> advv[/Talos version, extensions release HeimdallOS,<br/>Kubernetes version, 1. amd64 or 2. arm64<br/>versions with or without v/]
  advv -- "not a release" --> advv
  advv --> sb[/Use Secure Boot with your own keys? y/N/]
  sb --> pqcv{Talos 1.15 or later,<br/>and no Talos bundle yet?}
  pqcv -- no --> hasz
  pqcv -- yes --> pqq[/Use post-quantum certificates for the Talos API? Y/n<br/>its CA and certificates ML-DSA-65/]
  pqq --> hasz{zot in .thyra,<br/>or --zot?}
  hasz -- yes --> inst
  hasz -- no --> zq[/Run a registry cache, zot, for the machines?<br/>default: yes with Secure Boot or HeimdallOS/]
  zq -- no --> inst
  zq -- yes --> zw[/Where should it run?<br/>here, or host:port/]
  zw -- bad host or port --> zw
  zw --> inst

  inst{Secure Boot or HeimdallOS,<br/>and no --installer?}
  inst -- no --> instset
  inst -- yes --> repo[/Which repository should the installer go to? no tag<br/>default zot/talos/installer with a cache,<br/>zot/heimdallos/installer for HeimdallOS/]
  repo -- "a tag, a scheme, not a repository" --> repo
  repo --> instset

  instset{Which installer?}
  instset -- "none: the Image Factory's" --> flux
  instset -- "in zot" --> inzot[thyra pushes with zot's admin login,<br/>the machines pull with theirs] --> flux
  instset -- "another registry" --> priv[/Is that repository private?/]
  priv -- yes --> login[/The machines' user name and read-only token<br/>.thyra/registry-auth.yaml/] --> pushchk
  priv -- no --> pushchk[check that you can push;<br/>warn if not]
  pushchk --> flux

  flux{Is the repository's<br/>remote URL known?}
  flux -- no --> tq
  flux -- yes --> fq[/Add the Flux Operator and a FluxInstance? y/N/]
  fq --> tq[/Let tuppr upgrade Talos and Kubernetes? Y/n/]
  tq --> adv2{--advanced?}
  adv2 -- no --> write
  adv2 -- yes --> advm[/NTP servers, comma-separated<br/>Install disk: 1. pick it from each machine's own disks,<br/>once bootstrap has read them default, 2. a Talos CEL disk selector<br/>Control planes run workloads? Y/n<br/>CA key type: 1. ecdsa-p384, 2. ecdsa-p256, if no CA yet/]
  advm -- "not a host or IP; a selector Talos refuses" --> advm
  advm --> write[write machineconfig/: cluster.yaml, common/,<br/>controlplane/, worker/, machines/;<br/>bootstrap/ for Cilium and Flux; tuppr's; zot's config and<br/>common/registry-cache.yaml]
  write --> sec

  sec[secrets in .thyra, each only if missing:<br/>Talos bundle, post-quantum if asked;<br/>admin token; private CA, P-384 or --key-type,<br/>and Thyra's certificate; Secure Boot keys]
  sec --> adv3{thyra init --advanced?}
  adv3 -- no --> next
  adv3 -- yes --> netw[/Set up VLANs, bridges for VMs, or a storage network? y/N<br/>Set up partitions for your own data? y/N<br/>yes: thyra bootstrap asks about them/] --> next
  next([Next: thyra bootstrap, which asks for what depends<br/>on the hardware once it has read that])
```

## thyra bootstrap

```mermaid
flowchart TD
  b0([thyra bootstrap]) --> can{podman or Docker answers,<br/>and git can commit?}
  can -- no --> errcan[[error: what is missing, before any question]]
  can -- yes --> init[the thyra init tree above]
  init --> fresh{Did init just write machineconfig/,<br/>on a terminal?}
  fresh -- yes --> goon[/Start the bootstrap? Y/n<br/>or edit machineconfig/ first/]
  goon -- no --> later([stop: run thyra bootstrap again when ready])
  goon -- yes --> left
  fresh -- "no: you kept the settings that were there" --> left
  left{Machines an earlier run left waiting,<br/>their disks not settled?}
  left -- no --> nodes
  left -- yes --> leftq[/Continue with them from the last run? Y/n<br/>no: they ask again when turned off and on/]
  leftq --> nodes
  nodes[/How many machines, or their names; with machines<br/>there already: how many more<br/>--nodes; default 1, else none/]
  nodes -- "not 1 to 64, or a bad or repeated name" --> nodes
  nodes --> rolec{New machines, fewer than 3 control<br/>planes, and more than one machine in all?}
  rolec -- "no: the lone machine is a control plane,<br/>a fourth or later one a worker" --> roles
  rolec -- yes --> roleq[/How many control planes in total? counting machines you add later<br/>--controlplanes; default 3 from three machines on, else 1/]
  roleq -- "even, or fewer than there are" --> roleq
  roleq --> roles[say each new machine's role:<br/>it keeps it until it is reinstalled]
  roles --> gone{Does each machine<br/>that was installed answer?}
  gone -- yes --> runq
  gone -- no --> goneq[/Was it wiped? y/N<br/>no: it may just be turned off<br/>yes: install it again, with what its Machine says/]
  goneq --> runq{--advanced, or asked for in thyra init, and machines<br/>that run already, without networks in common/?}
  runq -- no --> try
  runq -- yes --> runa[/Set up VLANs, bridges for VMs, or a storage network? Y/n/]
  runa -- no --> try
  runa -- yes --> runl[read each machine's ports and addresses over its Talos API;<br/>common/links.yaml? as below]
  runl -- "one doesn't answer, or is another machine" --> errrun[[error: nothing has changed]]
  runl --> runn[/The questions about networks below, but for the pod and service subnets<br/>and the network of Kubernetes and etcd; each machine's address on each/]
  runn --> runc[the same files, with controlplane/issuer.yaml in place of the endpoint<br/>so that the pods' tokens stay valid; each machine's own part into its Machine;<br/>commit message? push? as below. Say what is left to do: Cilium's values,<br/>thyra sync, then the shared address as the endpoint]
  runc --> runm{New machines?}
  runm -- yes --> try
  runm -- no --> runend([stop: the machines change with thyra sync])
  try[render a config for each new machine]
  try -- "a mistake in the documents" --> errtry[[error: fix it]]
  try --> preview
  preview[/"show the files the commit holds; Commit message?<br/>default feat(cluster): add the cluster's config,<br/>or chore(cluster): update … later; d shows the diff"/]
  preview -- n --> stopc[[stop: the changes stay staged]]
  preview -- "Enter, or a message of your own" --> commit
  commit[commit of machineconfig/, bootstrap/, clusters/<br/>and infrastructure/tuppr/]
  commit --> pushq[/Push it to origin now? y/N<br/>--yes pushes; --no-push or no remote: no/]
  pushq --> zot{zot?}
  zot -- here --> zup[start it, or keep the one running]
  zot -- elsewhere --> zchk[check that it answers; warn if not]
  zot -- none --> isos
  zup --> isos
  zchk --> isos
  isos{Machines that haven't asked for a config yet?<br/>also those in machines/ that aren't installed,<br/>such as one that was reset: they keep what that says}
  isos -- none --> thyra
  isos -- some --> iso[boot ISO per machine, or one with --shared-iso;<br/>an ISO that is there is kept] --> thyra
  thyra{Does Thyra answer<br/>at its URL already?}
  thyra -- yes --> useit[use it: a thyra serve<br/>in this checkout holds the secrets]
  thyra -- no --> runit[run Thyra in this process,<br/>holding the secrets]
  useit --> enrol
  runit --> enrol
  enrol{Any machines left to enrol?}
  enrol -- no --> set
  enrol -- yes --> wait[you flash and boot them; wait for each<br/>to ask with its token, up to --timeout;<br/>say so if one stopped, for an old install on a disk;<br/>after 2 minutes: say why one may be silent]
  wait -- timeout --> errt[[error: a rerun keeps waiting]]
  wait --> hold[note each in .thyra/waiting/,<br/>with keys made for it alone] --> set
  set{Machines that wait and<br/>aren't settled yet?}
  set -- none --> own
  set -- some --> meet["give each a config to wait with: DHCP on every port,<br/>those keys, and an install selector that matches no disk"]
  meet --> hw[read each machine's hardware over its Talos API and show it:<br/>system, CPU, memory, Secure Boot, disks and what is on them, network ports]
  hw --> dk{Does its install selector<br/>pick exactly one disk?}
  dk -- yes --> pt
  dk -- "no, with --yes" --> errdk[[error: no disk has been touched]]
  dk -- no --> dkp[/Install on which disk? a number<br/>selector by model, else bus path, into common/install.yaml;<br/>into its Machine where it differs from the others/]
  dkp --> pt
  pt{--advanced, or asked for in thyra init,<br/>and the first machine of a new cluster?}
  pt -- no --> room
  pt -- yes --> ptq[/How much of that disk should Talos use? Enter: all of it<br/>Add a volume? by name: which disk it should be on, how big, and a filesystem or raw<br/>common/volumes.yaml/] --> room
  room{Is there room for each volume<br/>on the machine's disks?}
  room -- yes --> lk
  room -- "its disk holds something else" --> roomw[/Wipe it as well? y/N/] --> room
  room -- no --> without[/Continue without it on this machine? Y/n<br/>into its Machine/]
  without -- yes --> room
  without -- no --> stopv[[stop: no disk has been touched]]
  lk{common/links.yaml?}
  lk -- no, on a terminal --> lkl[list all its network ports,<br/>first the one that reached Thyra] --> cab{More than one port<br/>not asked about yet?}
  lk -- yes --> lkm[the machine's ports get those names by bus path]
  cab -- yes --> pull[/Pull a cable out, or plug one in<br/>Enter: go through the list/]
  pull -- a port lost its cable, or has one now --> nm[/What should that port be called?/] --> cab
  pull -- "the machine stops answering:<br/>that was the cable it reaches Thyra through" --> replug[wait until it is plugged back in] --> nm
  pull -- Enter --> lkn
  cab -- "no" --> lkn[/What should enp2s0 be called? for each that is left; Enter: lan for the one<br/>that reached Thyra, else Talos's name; LinkAliasConfig by bus path into common/links.yaml/]
  lkn --> st
  lkm --> st{spec.network.addresses<br/>static?}
  st -- yes --> sta[/the machine's address/prefix, gateway, DNS<br/>defaults: its DHCP lease, read from Talos;<br/>asked again until valid; into its Machine/]
  st -- no --> adv4
  sta --> adv4{--advanced, or asked for in thyra init,<br/>and the first machine of a new cluster?}
  adv4 -- no --> subq
  adv4 -- yes --> nets[/Should VMs be able to join lan? Who should use each of the other ports, with which subnet?<br/>Add a VLAN? by ID: its name, the port that carries it, who uses it<br/>Which network should Kubernetes and etcd use? Which address should the Kubernetes API have?<br/>Which subnets should the pods and services use?<br/>common/networks.yaml, controlplane/etcd.yaml and vip.yaml, the endpoint, Cilium's values/]
  nets --> subq{Networks where the machines<br/>have a subnet?}
  subq -- yes --> ownq[/the machine's address on each;<br/>default: the host part of its address on lan; into its Machine/] --> netq
  subq -- no --> netq{Does its config say more of its network<br/>than DHCP on every port?}
  netq -- no --> ext
  netq -- yes --> tryn[it tries that network for a minute] -- "Thyra reaches it there: it stays" --> ext
  tryn -- "Thyra doesn't: it goes back by itself,<br/>and is asked again" --> st
  ext{Extensions the hardware wants<br/>and the schematic lacks?}
  ext -- yes, on a terminal --> exta[/Add them? default yes; every machine of a new cluster wants it: cluster.yaml,<br/>else only those machines: Machine spec.extensions/]
  ext -- no --> wd
  exta --> wd{A new cluster without common/watchdog.yaml,<br/>and a machine with a hardware watchdog?}
  wd -- yes, on a terminal --> wda[/Use the hardware watchdog? default yes/]
  wd -- "no; it says where it found none" --> wipe
  wda --> wipe[/the disks that will be wiped, one line each:<br/>Wipe them? y/N/p; --yes: yes/]
  wipe -- p --> again[/each machine's disk again, by number, and the partitions/] --> wipe
  wipe -- no --> stopw[[stop: no disk has been touched;<br/>a rerun continues with the machines]]
  wipe -- yes --> more[wipe the disks that volumes need:<br/>Talos wipes the one it's installed on by itself] --> add[machines/name.yaml for each, with its role and all of that;<br/>endpoint = the first control plane;<br/>commit message? push? as above]
  add --> own
  own{Your own installer?}
  own -- "no: the Image Factory's" --> fac[register each schematic<br/>with the Image Factory] --> install
  own -- yes --> there{Does its registry have each schematic's installer<br/>installer/schematic id:version?}
  there -- yes --> install
  there -- no --> build[build the missing ones with the distribution's imager,<br/>signed with Secure Boot, and push them] --> install
  there -- "can't reach the registry" --> unr{--allow-unreachable-installer?}
  unr -- no --> errinst[[error: the machines install from it]]
  unr -- "yes: only the machines reach it" --> warninst[warn: it must be there already] --> install
  install[hand each machine that waits its real config, over its Talos API;<br/>they install and reboot; wait until the control planes run from their disks,<br/>and have their volumes]
  install --> etcdq{etcd bootstrapped?}
  etcdq -- no --> eb[etcd bootstrap] --> workers
  etcdq -- yes --> workers
  workers[wait until the workers run from their disks:<br/>a control plane signs their certificates] --> k8s
  k8s[wait until Kubernetes answers with every node;<br/>Flux's pull secret if needed] --> boot
  boot[apply bootstrap/ once, in name order: Cilium, Flux;<br/>wait for their Jobs; skip files kube-system/thyra-bootstrap names] --> fluxp
  fluxp{Flux's file: has origin<br/>this commit?}
  fluxp -- "yes, or no Flux" --> ready
  fluxp -- no --> fpush[/Push it now? Y/n<br/>--yes pushes; --no-push: no/]
  fpush -- yes --> ready
  fpush -- no --> fwait[Flux waits: push, then run<br/>thyra bootstrap again] --> ready
  ready[wait until every node is Ready and etcd runs on every control plane;<br/>write .thyra/talosconfig and kubeconfig] --> lock
  lock[stop Thyra, if this process ran it] --> done([cluster up, with next steps])
```

## A second run

Both commands show the existing settings, and ask if you want to keep them, before they do what's
missing. A second `thyra init` writes nothing new. A second `thyra bootstrap` asks how many more
machines there are (none by default). Without any, nothing new is committed, the ISOs are kept,
and since every machine is in `machines/` and etcd is already running, it ends after checking that
Kubernetes answers. If there are more, by number, by name, or in `--nodes`, only those are
enrolled. In a running cluster, `thyra node add <name>` does that without the rest.

If a run was interrupted, the next one continues where it stopped. A machine whose disk wasn't
picked has no file in `machines/` yet. It still waits, or asks again when you turn it off and on,
and we read its hardware and ask about it once more. One with a file there has no questions left,
so it gets its real config and installs. Only a machine that has been reset since
(`thyra node reset`) is asked about again, though it keeps what its file says.
