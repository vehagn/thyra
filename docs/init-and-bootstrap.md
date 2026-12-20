# thyra init and thyra bootstrap, as decision trees

What `thyra init` and `thyra bootstrap` ask and do, step by step. Rounded boxes start and
end a run. Parallelograms are questions. Diamonds are choices thyra makes itself. Boxes
with double edges stop the run with an error.

Every question takes a flag instead (`--name`, `--secure-boot`, `--zot`, ...), and
`~/.config/thyra/config.yaml` can hold defaults for some of them. With `--yes`, or without
a terminal, nothing is asked: each question takes its default, and a flag value that
doesn't pass its check is an error. (Secure Boot without `--installer` then keeps the
signed installer in zot here, as the wizard's default does, and Talos 1.15 or later gets a
post-quantum Talos API unless `--pqc=false`.) On a terminal, an answer that doesn't pass is asked
again. Ctrl-C at any question ends the run (exit 130), and changes nothing the question
was about; a second Ctrl-C during a slow step ends it at once. `thyra reset` starts the
repository over.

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
  ctx -- "yes: kept<br/>(--thyra-url, --tls, ... warned as changing nothing)" --> scaf
  ctx -- no --> url[/Where machines reach Thyra<br/>default https://this machine:8443/]
  url -- "not https://host:port" --> url
  url --> ipq{IP or name?<br/>--tls decides if given}
  ipq -- IP --> pca[private CA]
  ipq -- name --> le[/Let's Encrypt through<br/>Cloudflare DNS? Y/n/]
  le -- no --> pca
  le -- yes --> mail[/Email for the<br/>Let's Encrypt account/]
  mail -- not an email --> mail
  mail --> acme[Let's Encrypt]
  pca --> wctx[write .thyra/context.yaml,<br/>git-ignore .thyra/]
  acme --> wctx
  wctx --> scaf

  scaf{talos/cluster.yaml?}
  scaf -- "valid: kept<br/>(--name, --zot, ... warned as changing nothing)" --> sec
  scaf -- "there, but broken" --> errscaf[[error: fix it first]]
  scaf -- no --> name[/The cluster's name<br/>default: the folder's/]
  name -- "not a-z, 0-9, -" --> name
  name --> sb[/Secure Boot with your own keys? y/N/]
  sb --> pqcv{Talos 1.15 or later,<br/>and no Talos bundle yet?}
  pqcv -- no --> hasz
  pqcv -- yes --> pqq[/A post-quantum Talos API? Y/n<br/>its CA and certificates ML-DSA-65/]
  pqq --> hasz{zot in .thyra,<br/>or --zot?}
  hasz -- yes --> inst
  hasz -- no --> zq[/Run a registry cache, zot?<br/>default: yes with Secure Boot/]
  zq -- no --> inst
  zq -- yes --> zw[/Where the machines reach it:<br/>here, or host:port/]
  zw -- bad host or port --> zw
  zw --> inst

  inst{Secure Boot,<br/>and no --installer?}
  inst -- no --> instset
  inst -- yes --> repo[/Installer repository, no tag<br/>default zot/talos/installer with a cache/]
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
  tq --> write[write talos/: cluster.yaml, common/,<br/>controlplane/, worker/, machines/;<br/>Flux files; tuppr's; zot's config and<br/>common/registry-cache.yaml]
  write --> sec

  sec[secrets in .thyra, each only if missing:<br/>Talos bundle, post-quantum if asked;<br/>admin token; private CA, P-384 or --key-type,<br/>and Thyra's certificate; Secure Boot keys]
  sec --> pw{Web password set?}
  pw -- yes --> rem
  pw -- no --> pwq[/Web password, twice<br/>empty: web login off/]
  pwq -- "too short, too long, or the two differ" --> pwq
  pwq --> rem[remember the cluster in ~/.config/thyra]
  rem --> next([Next: edit talos/ for your hardware,<br/>then thyra bootstrap])
```

## thyra bootstrap

```mermaid
flowchart TD
  b0([thyra bootstrap]) --> init[the thyra init tree above]
  init --> fresh{Did init just write talos/,<br/>on a terminal?}
  fresh -- yes --> goon[/Go on with the bootstrap?<br/>or edit talos/ first/]
  goon -- no --> later([stop: run thyra bootstrap again when ready])
  goon -- yes --> nodes
  fresh -- no --> nodes
  nodes[/How many machines, or their names<br/>--nodes; default 1/]
  nodes -- "not 1 to 64, or a bad or repeated name" --> nodes
  nodes --> signk{Does allowed_signers trust<br/>your git signing key?}
  signk -- yes --> commit
  signk -- no --> addk[/Add it to ~/.config/thyra/allowed_signers?/]
  addk -- no --> errk[[error: Thyra acts only on signed commits]]
  addk -- yes --> commit
  commit[signed commit of talos/ and clusters/;<br/>push, unless --no-push or no remote]
  commit --> zot{zot?}
  zot -- here --> zup[start it, or keep the one running]
  zot -- elsewhere --> zchk[check that it answers; warn if not]
  zot -- none --> own
  zup --> own
  zchk --> own
  own{Your own installer?}
  own -- "no, plain schematic" --> isos
  own -- "no, with extensions or kernel args" --> fac[register the schematic<br/>with the Image Factory] --> isos
  own -- yes --> there{Does its registry have<br/>this Talos version?}
  there -- yes --> isos
  there -- no --> build[build it, signed with Secure Boot,<br/>and push it] --> isos
  there -- "can't reach the registry" --> unr{--allow-unreachable-installer?}
  unr -- no --> errinst[[error: the machines install from it]]
  unr -- "yes: only the machines reach it" --> warninst[warn: it must be there already] --> isos
  isos{Machines not in machines/ yet?}
  isos -- none --> thyra
  isos -- some --> iso[boot ISO per machine, or one with --shared-iso;<br/>an ISO that is there is kept] --> thyra
  thyra{Does Thyra answer<br/>at its URL already?}
  thyra -- yes --> useit[use it]
  thyra -- no --> runit[run Thyra in this process]
  useit --> enrol
  runit --> enrol
  enrol{Any machines left to enrol?}
  enrol -- no --> install
  enrol -- yes --> wait[you flash and boot them; wait for each<br/>to ask with its token, up to --timeout]
  wait -- timeout --> errt[[error: a rerun goes on waiting]]
  wait --> add[machines/name.yaml for each: control planes<br/>up to 3, never 2; the rest workers;<br/>endpoint = the first control plane;<br/>signed commit and push]
  add --> install
  install[lend the secrets: machines fetch their configs,<br/>install and reboot; wait for Talos]
  install --> etcdq{etcd bootstrapped?}
  etcdq -- no --> eb[etcd bootstrap] --> k8s
  etcdq -- yes --> k8s
  k8s[wait for Kubernetes; write .thyra/talosconfig<br/>and kubeconfig; Flux's pull secret if needed]
  k8s --> lock[take the secrets back] --> done([cluster up, with next steps])
```

## A second run

Both commands keep what is there and do what is missing. A second `thyra init` asks only
for what it doesn't have yet (in practice, the web password, if you left it empty). A
second `thyra bootstrap` commits nothing new, keeps the ISOs, finds every machine in
`machines/` and etcd bootstrapped, and ends after checking that Kubernetes answers. Run
with more names in `--nodes`, it enrols only the new machines.
