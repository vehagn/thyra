#!/usr/bin/env bash
# just lab walkthrough: set up a whole cluster the way the README tells a new user to,
# with Secure Boot on, against Talos VMs: install the thyra CLI, thyra init in an empty
# repository, edit cluster.yaml, thyra bootstrap. One more machine then joins (thyra node
# add), on Talos Linux with partitions of its own. Next come later changes (thyra sync), a mistake in a machine's network among them, and a
# volume for pods.
# The networks for VMs follow (thyra bootstrap --advanced), with Multus and a pod in place of a
# VM. Then come the upgrades: Talos to a newer version (thyra sync), from a second signed installer
# that zot itself keeps, and Kubernetes (tuppr, or talosctl by hand). After that the last machine is
# installed again (thyra node replace), and once more from a boot medium that it always starts from. It
# then leaves for good (thyra node remove). In the end
# it comes back with an old install on another disk. Lastly, every machine is wiped, and the cluster
# comes back from a backup (thyra backup and restore), in a new clone of its repository.
#
# WALK_PART picks a part of all this, so that CI can go through them side by side. All of them start with steps
# 1 to 8. networks goes on with 9, 10, 14 and 17, upgrades with 11 and 12, machines with 13, and disks with 14 to 16.
# short stops after step 8, and ipv6 after step 10. Without the upgrades, the machines start on the newest versions.
#
# This uses nothing but the CLI as a user runs it, in a repository of its own. The only things a
# user would do by hand and this does for them are editing files, powering machines on,
# answering what thyra bootstrap asks, and pulling a cable.
#
# The VMs have UEFI firmware in setup mode and a TPM (swtpm), so the boot ISO enrols the
# Secure Boot keys the way real firmware does, and every node must report
# `secureBoot: true` in the end. Their disks are encrypted with the TPM, as thyra init suggests, and
# we look for a secret on them the way someone who took them out would.
#
# Needs Linux on amd64 with KVM, QEMU with OVMF, swtpm, talosctl, go, crane, yq, jq, git,
# openssl, kubectl and a container engine. Settings: WALK_PART (all, short, networks, ipv6, upgrades, machines, or disks),
# WALK_NODES (3; the last one is the one that joins later, so at least 2), WALK_SECUREBOOT (true),
# WALK_UPGRADE (true, unless the installer is the Image Factory's: start on older versions,
# WALK_FROM and Kubernetes WALK_KUBERNETES, and upgrade from them; one machine then gets an extension
# of its own), WALK_FROM_EXTENSIONS (the extensions that go with WALK_FROM, for HeimdallOS), WALK_DISTRIBUTION
# (talos, or heimdallos: HeimdallOS at HEIMDALLOS_VERSION, extensions from
# HEIMDALLOS_EXTENSIONS, from an installer thyra builds), and the lab's LAB_MEMORY,
# LAB_CPUS, LAB_CIDR and LAB_GATEWAY. What differs between the two, so that both ways are
# tried: WALK_TUPPR (true with HeimdallOS: tuppr upgrades Kubernetes, and helm installs it; false:
# talosctl upgrade-k8s does), WALK_CNI (cilium for HeimdallOS, flannel for Talos Linux: thyra init --cni),
# WALK_ENCRYPTION (true with Cilium: thyra init --pod-encryption; it needs tcpdump),
# WALK_ADDRESSES (static, or dhcp: thyra init --addresses), WALK_CONTROLPLANES (1, the
# others being workers, or 3: thyra bootstrap --controlplane-nodes), WALK_CABLE (the one to
# pull: net0, which a machine reaches Thyra by, or net1, its other link's) and WALK_ADVANCED
# (start: the first thyra bootstrap has --advanced, and asks about partitions, VLANs, bridges, a
# shared address for the Kubernetes API, and IPv6. later: it asks about the networks once the cluster runs,
# and a volume is written by hand). The part ipv6 is always start, with a router that announces the
# machines' IPv6 subnet, which needs radvd.
source hack/lab/lib.sh

WALK_NODES=${WALK_NODES:-3}
WALK_SECUREBOOT=${WALK_SECUREBOOT:-true}
WALK_PQC=${WALK_PQC:-true}
WALK_UPGRADE=${WALK_UPGRADE:-true}
WALK_NAME=${WALK_NAME:-walk}
WALK_PART=${WALK_PART:-all}
case $WALK_PART in
  all | upgrades) ;;
  short | networks | machines | disks) WALK_UPGRADE=false ;;
  ipv6) WALK_UPGRADE=false WALK_ADVANCED=start ;;
  *) die "WALK_PART is $WALK_PART: want all, short, networks, ipv6, upgrades, machines, or disks" ;;
esac
# part <name...>: we go through one of these parts.
part() { [ "$WALK_PART" = all ] || [[ " $* " == *" $WALK_PART "* ]]; }
WALK_DISTRIBUTION=${WALK_DISTRIBUTION:-talos}
if [ "$WALK_DISTRIBUTION" = talos ]; then
  WALK_CNI=${WALK_CNI:-flannel} WALK_ADDRESSES=${WALK_ADDRESSES:-dhcp} WALK_CONTROLPLANES=${WALK_CONTROLPLANES:-3}
  WALK_CABLE=${WALK_CABLE:-net1} WALK_ADVANCED=${WALK_ADVANCED:-start} WALK_TUPPR=${WALK_TUPPR:-false}
else
  WALK_CNI=${WALK_CNI:-cilium} WALK_ADDRESSES=${WALK_ADDRESSES:-static} WALK_CONTROLPLANES=${WALK_CONTROLPLANES:-1}
  WALK_CABLE=${WALK_CABLE:-net0} WALK_ADVANCED=${WALK_ADVANCED:-later} WALK_TUPPR=${WALK_TUPPR:-true}
fi
WALK_KUBERNETES=${WALK_KUBERNETES:-v1.37.3}
[ "$WALK_CNI" = cilium ] && WALK_ENCRYPTION=${WALK_ENCRYPTION:-true} || WALK_ENCRYPTION=false
# The version the machines run: Talos's, or HeimdallOS's own. talosctl stays Talos's, which
# HeimdallOS keeps its API for. newest is the one that they're upgraded to.
case $WALK_DISTRIBUTION in
  talos) newest=$TALOS_VERSION WALK_FROM=${WALK_FROM:-v1.15.0-rc.0} ;;
  heimdallos)
    newest=${HEIMDALLOS_VERSION:-v1.15.0-heimdall.4} newest_extensions=${HEIMDALLOS_EXTENSIONS:-v1.15.0}
    WALK_FROM=${WALK_FROM:-v1.15.0-heimdall.3} WALK_FROM_EXTENSIONS=${WALK_FROM_EXTENSIONS:-v1.15.0-rc.0}
    ;;
  *) die "WALK_DISTRIBUTION is $WALK_DISTRIBUTION: want talos or heimdallos" ;;
esac
# An installer of our own: for Secure Boot, and for HeimdallOS, which has no Image Factory.
own_installer=false
if [ "$WALK_SECUREBOOT" = true ] || [ "$WALK_DISTRIBUTION" != talos ]; then own_installer=true; fi
[ "$own_installer" = true ] || WALK_UPGRADE=false
if [ "$WALK_UPGRADE" = true ]; then
  WALK_VERSION=$WALK_FROM extensions=${WALK_FROM_EXTENSIONS:-}
else
  WALK_VERSION=$newest extensions=${newest_extensions:-}
fi
first=$((WALK_NODES - 1)) last=node-$WALK_NODES
[ "$first" -ge 1 ] || die "WALK_NODES is $WALK_NODES: want 2 at least, since the last one joins later"
WALK_DIR="$PWD/build/walkthrough"
# The VMs' state: a short path, because swtpm's control socket lives under it and a unix
# socket path may be at most 107 characters.
WALK_STATE=${WALK_STATE:-/tmp/thyra-walkthrough}
vms="$WALK_STATE/$WALK_NAME"
repo="$WALK_DIR/cluster"
machines="$repo/machineconfig/machines"
registry_port=5000
zot_port=5443
# On the lab's network: the address that the control plane nodes share, and the one of the pod in place
# of a VM. That pod is on VLAN 30 as well, where this machine has 10.30.0.1.
shared=${LAB_GATEWAY%.*}.50 guest=${LAB_GATEWAY%.*}.60
# The machines' IPv6 subnet, where this machine has ::1.
six=fd10:5:0:110
MULTUS_VERSION=${MULTUS_VERSION:-v4.3.2}

step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
note() { printf '   %s\n' "$*"; }
# run <thyra arguments...>: the CLI, run in the user's repository, shown as they'd type it.
run() {
  printf '   $ thyra %s\n' "$*"
  (cd "$repo" && thyra "$@")
}
# start <name> <thyra arguments...>: the same, in the background, so that this script can power
# the machines on which it waits for. It runs on a terminal, where it asks what --yes leaves
# out and reply answers. What it says goes to <name>.log.
start() {
  local name=$1
  shift
  printf '   $ thyra %s &\n' "$*"
  # set -e would end this subshell on a failure before it writes the exit code.
  (cd "$repo" || exit
   rc=0
   TERM=dumb nohup script -qefc "thyra $*" /dev/null < "$WALK_DIR/keyboard" > "$WALK_DIR/$name.log" 2>&1 || rc=$?
   echo "$rc" > "$WALK_DIR/$name.exit") &
  echo $! > "$WALK_DIR/$name.pid"
  shown=0 heard=0 cable=in vlan=30 talos=10GB volumes="data osd photos"
}
# reply <name>: answer what it asks, as a person at that terminal does. False if it asks
# nothing now: a question is a line that hasn't ended.
reply() {
  local new="$WALK_DIR/$1.new" question answer=""
  tail -c "+$((heard + 1))" "$WALK_DIR/$1.log" > "$new" 2> /dev/null || return 1
  [ -n "$(tail -c 1 "$new")" ] || return 1
  question=$(tail -n 1 "$new")
  case $question in
    # The VMs have none of the NVMe drives that thyra init's selector asks for.
    "Install on which disk?"*) answer=vda ;;
    # Asked twice where that is the cable the machine reaches Thyra by: then it goes back in.
    "Pull a cable out"*)
      if [ "$cable" != leave ]; then
        if [ "$cable" = in ]; then cable=out; else cable=in; fi
        pull "$cable"
        answer=none
      else
        answer=n
      fi ;;
    "What should VLAN "*) answer=iot ;;
    # A machine that joins, and differs from the others.
    "Which extra settings should "*) answer=custom ;;
    "Should "*" get the same partitions as the others?"*) answer=n ;;
    "What should this type of machine be called?"*) answer=roomy ;;
    "What should "*" be called?"*"[lan]"*) ;;
    "What should "*" be called?"*)
      answer=storage
      if [ "$cable" = out ]; then
        cable=in
        pull in
      fi ;;
    # The partitions: data gets what Talos leaves of the main disk. The other one, which has something
    # on it, is for osd, without a filesystem, and photos.
    "How much of "*" should Talos use?"*) answer=$talos ;;
    "Add a volume?"*) answer=${volumes%% *} volumes=${volumes#* } ;;
    "How big should osd be?"*) answer=1GB ;;
    "What should osd be?"*) answer=raw ;;
    "Which disk should "* | "How big should "* | "What should "*" be?"*) ;;
    # The networks: VMs join lan and VLAN 30, and the machines have addresses on storage as well.
    "Should VMs be able to join lan?"*) answer=y ;;
    "Who should use storage?"*) answer=machines ;;
    "Which subnet should the machines have on storage?"*) answer=10.6.0.0/24 ;;
    "Add a VLAN?"*) answer=$vlan vlan="" ;;
    "Which address should the Kubernetes API have?"*) answer=$shared ;;
    "Use IPv6 as well?"*) answer=y ;;
    "Which IPv6 subnet should the machines "*) answer=$six::/64 ;;
    # A router that announces the subnet is their gateway already.
    "Which IPv6 "*) ;;
    "Set up VLANs"* | "Which port should carry "* | "Who should use iot?"* | "Which network should "* | "Which subnet should "*) ;;
    # Only once, since it asks again when the machine doesn't answer there.
    "Which address should node-1 have? "*) answer=$mistake mistake="" ;;
    "Keep these settings"* | "Commit message"* | "Which address should "* | "Which gateway?"* | "Which DNS servers?"*) ;;
    # What a snapshot is restored on has been wiped, so that is the default.
    *"Was it wiped?"*"[Y/n]"*) ;;
    "Which machine takes its place?"*) ;; # itself
    "Push "* | "Wipe it?"* | "Wipe them?"* | "Wipe it, and install "* | *" Wipe it as well, "*) answer=y ;;
    # The runner's own CPU decides which microcode it offers, and QEMU pauses a VM whose
    # watchdog runs out.
    "Add "* | "Use the hardware watchdog?"*) answer=n ;;
    *": ") die "thyra $1 asks what this script has no answer to: $question" ;;
    *) return 1 ;;
  esac
  heard=$((heard + $(wc -c < "$new")))
  [ "$answer" = none ] || printf '%s\n' "$answer" >&"$keyboard"
}
# machine <address>: what talosctl knows of a VM.
machine() { lab_sudo cat "$vms/state.yaml" | VM=$1 yq '.clusterinfo.nodes[] | select(.ips[] == strenv(VM))'; }
vm_name() { machine "$1" | yq .name; }
# mmc_of <address>: its mmc disk.
mmc_of() { talosctl -n "$1" -e "$1" get disks -o json | jq -r 'select(.spec.transport == "mmc") | .metadata.id'; }
# blank_mmc <address>: wipe its mmc disk, so that its firmware finds nothing there.
blank_mmc() { lab_sudo dd if=/dev/zero of="$vms/$(vm_name "$1")-1.disk" bs=1M count=512 conv=notrunc status=none; }
# volume <address> <volume> <field>: what Talos says of one.
volume() { talosctl -n "$1" -e "$1" get volumestatus "$2" -o json | jq -r ".spec.$3"; }
# on_disk <address> <disk> <text...>: which of these a VM's disk has, for someone who takes the disk out.
on_disk() {
  local file
  file="$(vm_name "$1")-$2.disk"
  shift 2
  # tar leaves out what the VM has never written, which is most of it.
  lab_sudo tar -cSf - -C "$vms" "$file" | LC_ALL=C tr -s '\0' '\n' | LC_ALL=C grep -aoF "${@/#/--regexp=}" | sort -u || true
}
# pull <in|out>: node-1's cable WALK_CABLE, through its QEMU monitor. Which VM node-1 is, only
# its address says: talosctl lists them in the order they came up, and leaves the last one off.
pull() {
  local state=on ip
  [ "$1" = in ] || state=off
  ip=$(sed -n 's/.*Found node-1 at \([0-9.]*\).*/\1/p' "$WALK_DIR/bootstrap.log")
  # shellcheck disable=SC2016 # Perl's own variables
  lab_sudo perl -MIO::Socket::UNIX -e 'my $m = IO::Socket::UNIX->new(shift) or die "$!\n";
    print $m "@ARGV\n"; $m->shutdown(1); my @said = <$m>; die @said if grep { /^Error/ } @said' \
    "$vms/$(machine "$ip" | yq .name).monitor" set_link "$WALK_CABLE" "$state" || die "node-1's QEMU doesn't pull its cable"
  note "node-1: the cable of $WALK_CABLE is $1"
}
is_over() { [ -f "$WALK_DIR/$1.exit" ]; }
# show <name>: what it has said since the last time.
show() {
  local total
  total=$(wc -l < "$WALK_DIR/$1.log")
  [ "$total" -le "$shown" ] || sed -n "$((shown + 1)),${total}p" "$WALK_DIR/$1.log" | sed 's/^/   | /; s/\r$//'
  shown=$total
}
# unwrapped <name>: the same in one line, since errors are wrapped to the terminal's width.
unwrapped() { tr -s ' \n' ' ' < "$WALK_DIR/$1.log"; }
# until_it <name> <pattern>: wait until it says so.
until_it() {
  local start=$SECONDS
  until grep -q "$2" "$WALK_DIR/$1.log" 2> /dev/null; do
    if is_over "$1"; then show "$1"; die "thyra $1 stopped early"; fi
    if [ $((SECONDS - start)) -ge 1800 ]; then show "$1"; die "thyra $1 is stuck: 30 minutes without '$2'"; fi
    reply "$1" || sleep 5
  done
  show "$1"
}
# finish <name>: wait until it is over, and stop here if it failed.
finish() {
  local crashed died='process exited with error signal.*|QEMU failed to start: [^,]*$'
  until is_over "$1"; do
    reply "$1" || sleep 5
    show "$1"
    # A VM whose QEMU died never asks: stop now rather than wait for as long as thyra does.
    crashed=$(lab_sudo grep -rlE --include='*.log' "$died" "$WALK_STATE" 2>/dev/null | head -1 || true)
    [ -z "$crashed" ] || die "QEMU died ($(basename "$crashed" .log): $(lab_sudo grep -oE "$died" "$crashed" | head -1)); not Thyra, run it again"
    # Nobody is here to pick another disk in its boot menu, so thyra would wait in vain.
    ! grep -q "started from its boot medium instead of the disk" "$WALK_DIR/$1.log" \
      || die "thyra $1: a VM's firmware starts its boot medium, not the disk it's installed on"
  done
  show "$1"
  [ "$(cat "$WALK_DIR/$1.exit")" = 0 ] || die "thyra $1 failed (its Thyra's log: $repo/.thyra/state/thyra.log)"
}
# vm <address> <poweron|poweroff>: the power button of a VM, which its launcher has.
vm() {
  local node
  node=$(machine "$1")
  curl -fsS --retry 10 --retry-connrefused -X POST "http://$LAB_GATEWAY:$(yq .apiport <<< "$node")/$2"
  # The launcher leaves the VM's TPM running, with its state locked for the one after it.
  [ "$2" != poweroff ] || lab_sudo pkill -F "$(yq .tpmstatedir <<< "$node")/swtpm.pid" 2> /dev/null || true
  note "$1: $2"
}
# address <machine>: where its Machine says it is.
address() { yq '.spec.address' "$machines/$1.yaml"; }
# wait_for <what> <seconds> <command...>: poll until the command succeeds.
wait_for() {
  local what=$1 limit=$2 start=$SECONDS
  shift 2
  until "$@" > /dev/null 2>&1; do
    [ $((SECONDS - start)) -lt "$limit" ] || { "$@" || true; die "gave up waiting for $what after ${limit}s"; }
    sleep 5
  done
  note "$what (after $((SECONDS - start))s)"
}
# start_registry: an empty registry, since it keeps its images in memory.
start_registry() {
  nohup crane registry serve --address ":$registry_port" >> "$WALK_DIR/registry.log" 2>&1 &
  echo $! > "$WALK_DIR/registry.pid"
  wait_for "the registry answers" 30 curl -fs "http://127.0.0.1:$registry_port/v2/"
}
commit() {
  (cd "$repo" && git add -A && git commit -q -m "$1" && git push -q origin main)
  note "commit pushed: $1"
}

if [ "${1:-}" = destroy ]; then
  if [ -d "$repo/.thyra" ]; then (cd "$repo" && "$WALK_DIR/bin/thyra" zot down > /dev/null 2>&1) || true; fi
  for p in "$WALK_DIR"/*.pid; do
    [ ! -f "$p" ] || kill "$(cat "$p")" 2> /dev/null || true
  done
  [ ! -f "$WALK_DIR/radvd.pid" ] || lab_sudo pkill -F "$WALK_DIR/radvd.pid" 2> /dev/null || true
  lab_address remove 2> /dev/null || true # if it stopped before the VMs started
  if [ -d "$WALK_STATE/$WALK_NAME" ]; then
    lab_sudo talosctl cluster destroy --name "$WALK_NAME" --state "$WALK_STATE"
  fi
  lab_sudo rm -rf "$WALK_DIR" "$WALK_STATE"
  echo "The walkthrough is gone."
  exit
fi

[ "$(uname -s)" = Linux ] || die "the walkthrough needs Linux with KVM"
[ -w /dev/kvm ] || die "/dev/kvm is missing or not writable"
for t in talosctl go crane yq jq git openssl kubectl curl perl script ip; do require_tool "$t" "see docs/developing.md, Test lab"; done
require_tool "qemu-system-$([ "$LAB_ARCH" = amd64 ] && echo x86_64 || echo aarch64)" "install QEMU"
[ "$WALK_SECUREBOOT" != true ] || require_tool swtpm "install swtpm: the VMs need a TPM to keep their Secure Boot state"
[ "$WALK_PART" != ipv6 ] || require_tool radvd "install radvd: it announces the machines' IPv6 subnet, as a router does"
[ "$WALK_ENCRYPTION" != true ] || require_tool tcpdump "install tcpdump: it shows whether the traffic between pods is encrypted"
[ "$WALK_UPGRADE $WALK_TUPPR" != "true true" ] || require_tool helm "install Helm: it installs tuppr, in place of Flux"
require_container_cli
if [ -d "$WALK_DIR" ] || [ -d "$WALK_STATE" ]; then
  die "$WALK_DIR or $WALK_STATE exists: 'just lab walkthrough destroy' first"
fi

# Everything the CLI keeps outside the repository (registry logins) goes under the
# walkthrough's folder, so your own is left alone.
export XDG_CONFIG_HOME="$WALK_DIR/config"
unset THYRA_REPO_TOKEN TALOS_REGISTRY
export CONTAINER_CLI LAB_ARCH
mkdir -p "$WALK_DIR" "$XDG_CONFIG_HOME"
mkfifo "$WALK_DIR/keyboard"
exec {keyboard}<> "$WALK_DIR/keyboard"

step "1. Install the thyra CLI (here: built from this checkout; a release binary works the same)"
mkdir -p "$WALK_DIR/bin"
go generate -C thyra ./bootmedium
go build -C thyra -o "$WALK_DIR/bin/thyra" .
export PATH="$WALK_DIR/bin:$PATH"
note "$(thyra version)"

step "2. An empty repository with a remote"
git init -q --bare -b main "$WALK_DIR/remote.git"
mkdir -p "$repo"
(
  cd "$repo"
  git init -q -b main
  git config user.name "Walkthrough" && git config user.email walkthrough@example.com
  # Whatever signs your own commits (an agent, a password manager), these are unsigned.
  git config commit.gpgsign false
  git remote add origin "$WALK_DIR/remote.git"
)

step "3. thyra init: $WALK_DISTRIBUTION $WALK_VERSION, Thyra at the lab bridge's address, with a private CA"
sbflags=()
installer="$LAB_GATEWAY:$registry_port/talos/installer"
[ "$own_installer" != true ] || sbflags=(--installer "$installer")
[ "$WALK_SECUREBOOT" != true ] || sbflags+=(--secure-boot)
distflags=(--distribution "$WALK_DISTRIBUTION" --cni "$WALK_CNI" --addresses "$WALK_ADDRESSES")
[ "$WALK_DISTRIBUTION" = talos ] || distflags+=(--extensions-version "$extensions")
[ "$WALK_ENCRYPTION" != true ] || distflags+=(--pod-encryption)
[ "$WALK_TUPPR" != true ] || distflags+=(--tuppr)
[ "$WALK_UPGRADE" != true ] || distflags+=(--kubernetes-version "$WALK_KUBERNETES")
# A post-quantum Talos API (ML-DSA-65 CA): every talosctl call and Thyra's sync below
# then shake hands with ML-DSA certificates.
pqcflags=()
[ "$WALK_PQC" = true ] && pqcflags=(--pqc) || pqcflags=(--pqc=false)
run init --yes --name walkthrough "${distflags[@]}" --os-version "$WALK_VERSION" --arch "$LAB_ARCH" \
  --thyra-url "https://$LAB_GATEWAY:8443" "${sbflags[@]}" "${pqcflags[@]}"
if [ "$WALK_PQC" = true ]; then
  # ML-DSA-65's OID, for an openssl that doesn't know the name yet.
  yq '.certs.os.crt' "$repo/.thyra/cluster-secrets.yaml" | base64 -d \
    | openssl x509 -noout -text | grep -qE 'ML-DSA-65|2\.16\.840\.1\.101\.3\.4\.3\.18' \
    || die "--pqc: the Talos API CA is not ML-DSA-65"
  note "the Talos API CA is ML-DSA-65"
fi

step "4. Edit machineconfig/ for the hardware: schematic, serial numbers"
# One extension and one kernel argument, so the walkthrough sees that boot media and the
# installer carry what the schematic asks for. VMs have no serial number, and Talos would
# wait 90 seconds for one before each ask: enrolment.serial false leaves it out.
cluster="$repo/cluster.yaml"
yq -i '.spec.enrolment.serial = false |
  .spec.os.schematic.customization = {"extraKernelArgs": ["thyra.walkthrough=1"],
    "systemExtensions": {"officialExtensions": ["siderolabs/util-linux-tools"]}}' "$cluster"
lab_rollout "$repo"
sed -n '/^spec:/,$p' "$cluster" | grep -v '^ *#' | sed 's/^/   /'
# HeimdallOS has no Image Factory: its installer is the one thyra builds below.
[ "$WALK_DISTRIBUTION" != talos ] || run os schematic --register

if [ "$own_installer" = true ]; then
  if [ "$WALK_SECUREBOOT" = true ]; then
    step "Secure Boot: thyra init made the keys; thyra os installer signs and pushes the installer"
  else
    step "$WALK_DISTRIBUTION has no Image Factory: thyra os installer builds and pushes the installer"
  fi
  note "a registry on this machine, as the place the machines pull the installer from"
  start_registry
  # The bridge the machines will reach it on doesn't exist yet: push through localhost.
  run os installer --push-to "127.0.0.1:$registry_port/talos/installer"

  step "A registry cache: thyra zot up, in front of every registry and of this one"
  # The machines pull everything through zot, over TLS from the private CA, with zot's own
  # read-only login. This registry speaks plain HTTP: --upstream says so, and its mirror
  # falls back to it over http.
  run zot up --address "$LAB_GATEWAY:$zot_port" --upstream "http://$LAB_GATEWAY:$registry_port"
  sed 's/^/   | /' "$repo/machineconfig/common/registry-cache.yaml" | grep -E 'name:|url:'
fi

step "5. thyra bootstrap: commit, boot media, Thyra, enrol, install, etcd"
note "(in the background here, so that this script can power the VMs on when the ISO is ready)"
advanced=()
[ "$WALK_ADVANCED" != start ] || advanced=(--advanced)
mistake=""
# It asks about the networks again after that, which reply only answers once.
[ "$WALK_ADDRESSES $WALK_ADVANCED" != "static later" ] || mistake=10.6.0.2/24
lab_address add
start bootstrap bootstrap --nodes "$first" --controlplane-nodes "$WALK_CONTROLPLANES" --shared-iso --timeout 40m "${advanced[@]}"
until_it bootstrap "== Boot $first machine"

step "6. Power on $first machines with the ISO as their boot medium"
note "here: VMs with UEFI firmware in setup mode$([ "$WALK_SECUREBOOT" != true ] || echo ' and a TPM'), all booting one shared ISO (--shared-iso)"
tpm=()
[ "$WALK_SECUREBOOT" != true ] || tpm=(--with-tpm2)
mkdir -p "$WALK_DIR/talosctl"
lab_address remove
cd_iso="$repo/.thyra/iso/shared-$WALK_VERSION.iso" # an upgrade changes the version later on
# --with-iommu comes with a second NIC, net1, and --with-lldp has a switch announce itself on net0.
# The main disk has some 1.5 GB more than Talos needs, for a volume.
(cd "$WALK_DIR/talosctl" && lab_sudo talosctl cluster create dev --name "$WALK_NAME" --state "$WALK_STATE" \
  --arch "$LAB_ARCH" --talos-version "$TALOS_VERSION" \
  --cidr "$LAB_CIDR" --controlplanes "$WALK_NODES" --workers 0 \
  --memory "$LAB_MEMORY" --cpus "$LAB_CPUS" \
  --iso-path "$cd_iso" --skip-injecting-config --wait=false "${tpm[@]}" \
  --with-iommu --with-lldp \
  --disk-driver virtio --disk 13312 \
  --extra-disks 2 --extra-disks-on-controlplanes --extra-disks-size 2048 --extra-disks-drivers mmc,scsi)
# talosctl starts every VM at once. The last one is off again before its firmware is through.
# What that remembers now, next to nothing, is kept for step 13.
spare=$(lab_sudo cat "$vms/state.yaml" | yq '.clusterinfo.nodes[-1].ips[0]')
firmware="$vms/$(lab_sudo cat "$vms/state.yaml" | yq '.clusterinfo.nodes[-1].name')-flash1.img"
vm "$spare" poweroff
lab_sudo cp "$firmware" "$firmware.new"
# Where thyra bootstrap asks about partitions, the first machines have something on their other disk.
if [ "$WALK_ADVANCED" = start ]; then
  for n in $(lab_sudo cat "$vms/state.yaml" | yq '.clusterinfo.nodes[:-1][].name'); do lab_sudo mkfs.ext4 -qF "$vms/$n-2.disk"; done
fi
# This machine is on VLAN 30 too. It goes with the lab's bridge.
bridge=$(lab_sudo cat "$vms/state.yaml" | yq .bridgename)
lab_sudo ip link add link "$bridge" name walk-iot type vlan id 30
lab_sudo ip address add 10.30.0.1/24 dev walk-iot
lab_sudo ip link set walk-iot up
if [ "$WALK_ADVANCED" = start ]; then
  lab_sudo sysctl -q -w "net.ipv6.conf.$bridge.disable_ipv6=0"
  lab_sudo ip address add "$six::1/64" dev "$bridge" nodad
fi
if [ "$WALK_PART" = ipv6 ]; then
  # Like a router with an IPv6 subnet of its own and no IPv6 to the internet. The machines then make up an
  # address there as well (SLAAC), and send what isn't on their network to this machine.
  printf 'interface %s {\n  AdvSendAdvert on;\n  MaxRtrAdvInterval 10;\n  prefix %s::/64 { };\n};\n' "$bridge" "$six" > "$WALK_DIR/radvd.conf"
  lab_sudo radvd -C "$WALK_DIR/radvd.conf" -p "$WALK_DIR/radvd.pid" -m logfile -l "$WALK_DIR/radvd.log" -u root
fi

note "waiting for thyra bootstrap to finish (it enrols, installs, starts etcd and waits for Kubernetes)"
finish bootstrap
export TALOSCONFIG="$repo/.thyra/talosconfig" KUBECONFIG="$repo/.thyra/kubeconfig"

# served <count>: a machine asks Thyra for a config once, for the one it waits with. If it
# asks again, it was installed twice.
served() {
  local n
  n=$(grep -c '"msg":"config served"' "$repo/.thyra/state/thyra.log" || true)
  [ "$n" = "$1" ] || die "Thyra served $n configs, not $1"
}
# settled <name> <machine...>: thyra <name> read each machine's disks before it installed, and
# left none waiting.
settled() {
  local log="$WALK_DIR/$1.log" waiting n
  shift
  for n in "$@"; do
    grep -q "^ *$n  vd.*, virtio" "$log" || die "$(basename "$log"): it didn't say which disk it wipes on $n"
  done
  waiting=$(find "$repo/.thyra/waiting" -mindepth 1 2> /dev/null || true)
  [ -z "$waiting" ] || die "machines are left waiting: $waiting"
}
# in_cluster <count>: git, Talos and Kubernetes agree on the machines, and nothing is left to
# sync. With more control plane nodes than one, etcd has each of them.
in_cluster() {
  local list members
  run node list
  list=$(cd "$repo" && thyra node list --output json)
  jq -e --argjson n "$1" --arg v "$WALK_VERSION" \
    'length == $n and all(.[]; .state == "Ready" and .plan == "none" and .talos == $v)' <<< "$list" > /dev/null \
    || die "want $1 machines, all Ready and with nothing to sync: $list"
  members=$(talosctl -n "$(address node-1)" etcd members | tail -n +2 | wc -l)
  [ "$members" = "$(jq '[.[] | select(.role == "controlplane")] | length' <<< "$list")" ] \
    || die "etcd has $members members, and the cluster other control plane nodes: $list"
  [ "$WALK_ADVANCED" != start ] || in_kubernetes
}
# in_kubernetes: with IPv6, Kubernetes has both of the addresses that we gave each machine, IPv4 first.
in_kubernetes() {
  local f a want has
  for f in "$machines"/*.yaml; do
    a=$(yq .spec.address "$f")
    want="$a $(yq '.spec.patches[].addresses[].address | select(test("^'"$six"'"))' "$f" | sed 's|/64$||')"
    has=$(kubectl get node "$(basename "$f" .yaml)" -o json | jq -r '[.status.addresses[] | select(.type == "InternalIP").address] | join(" ")')
    [ "$has" = "$want" ] || die "Kubernetes has $has for $(basename "$f" .yaml), not $want"
    [ "$(kubectl get node "$(basename "$f" .yaml)" -o json | jq '.spec.podCIDRs | length')" = 2 ] || die "$(basename "$f" .yaml) doesn't have two subnets for its pods"
  done
}
mapfile -t names < <(seq -f 'node-%g' "$first")
settled bootstrap "${names[@]}"
served "$first"
# What came of the questions.
said() { grep -q "$2" "$WALK_DIR/$1.log" || die "$1.log doesn't say '$2'"; }
said bootstrap "Install on which disk?"
said bootstrap "at switch.example.com (Ethernet test port)"
# talosctl gives its VMs an i6300ESB, and the chipset has an iTCO. The first one that Linux finds is watchdog0.
said bootstrap 'node-1 has one (\(i6300ESB timer\|iTCO_wdt\))'
if [ "$WALK_CABLE" = net0 ]; then said bootstrap "node-1 answers again. It reaches Thyra through"; else said bootstrap "has lost its cable"; fi
[ "$WALK_ADDRESSES $WALK_ADVANCED" != "static later" ] || said bootstrap "node-1 didn't answer at 10.6.0.2 with its new network, so it went back to the old one"
if [ "$WALK_ADVANCED" = start ]; then
  for n in "${names[@]}"; do
    said bootstrap "sda on $n is wiped, and has room for osd"
    said bootstrap "$n's volumes are ready (osd, data, photos)"
  done
fi
grep -q 'match: disk.bus_path == ' "$repo/machineconfig/common/install.yaml" || die "common/install.yaml doesn't pick the disk that was asked about"

step "7. One more machine: thyra node add $last"
boots() { for n in "${names[@]}"; do talosctl -n "$(address "$n")" -e "$(address "$n")" read /proc/sys/kernel/random/boot_id; done; }
before=$(boots)
if [ "$WALK_ADVANCED" = start ]; then
  # Different from the others: Talos gets all of its disk, so it goes without data.
  start add node add "$last" --controlplane-nodes "$WALK_CONTROLPLANES" --shared-iso --timeout 40m
  cable=leave talos="" volumes="osd photos"
else
  start add node add "$last" --yes --shared-iso --timeout 40m
fi
until_it add "== Boot 1 machine"
vm "$spare" poweron
finish add
settled add "$last"
if [ "$WALK_ADVANCED" = start ]; then
  said add "$last's volumes are ready (osd, photos)"
  [ "$(yq '.spec.classes[]' "$machines/$last.yaml")" = roomy ] || die "$last's Machine doesn't have the class roomy"
  size=$(talosctl -n "$(address "$last")" -e "$(address "$last")" get volumestatus EPHEMERAL -o json | jq .spec.size)
  [ "$size" -gt 10000000000 ] || die "Talos took only $size bytes of $last's disk, not all of it"
fi
served "$WALK_NODES"
in_cluster "$WALK_NODES"
[ "$(boots)" = "$before" ] || die "a machine that was there already restarted"

mapfile -t addrs < <(cd "$machines" && for f in *.yaml; do yq '.spec.address' "$f"; done)
# The address Thyra saw a machine from is the machine's own only when nothing sits in between.
for a in "${addrs[@]}"; do
  [[ "$a" == "${LAB_GATEWAY%.*}."* ]] || die "Thyra saw a machine from $a, which is not on the lab network ${LAB_CIDR}"
done
[ "$WALK_NODES" -lt 3 ] || [ "$(cat "$machines"/*.yaml | grep -c 'role: controlplane')" = "$WALK_CONTROLPLANES" ] \
  || die "want $WALK_CONTROLPLANES control plane node(s), the others workers"
if [ "$WALK_ADDRESSES" = static ]; then
  # Static addresses: each lease was read from Talos while the machine waited (no guess), and
  # each Machine names its link by MAC, with the address, gateway and DNS.
  ! grep -q "Couldn't read .*'s network" "$WALK_DIR"/{bootstrap,add}.log || die "Thyra couldn't read a waiting machine's lease"
  for f in "$machines"/*.yaml; do
    [ "$(yq '[.spec.patches[].routes[].gateway] | join(" ")' "$f")" = "$LAB_GATEWAY" ] || die "$f has no static address with the lab's gateway"
  done
  note "static addresses written from the machines' leases"
fi
if [ "$WALK_CNI" = cilium ]; then
  # The nodes are NotReady until the Job in bootstrap/ has installed Cilium.
  note "waiting for the cilium-install Job and Ready nodes"
  for _ in $(seq 60); do kubectl -n kube-system get job cilium-install >/dev/null 2>&1 && break; sleep 5; done
  kubectl -n kube-system wait --for=condition=complete job/cilium-install --timeout=15m \
    || { kubectl -n kube-system logs job/cilium-install --tail=50 || true; die "the cilium-install Job did not finish"; }
  kubectl wait --for=condition=Ready nodes --all --timeout=10m || die "the nodes are not Ready with Cilium"
  ! kubectl -n kube-system get daemonset kube-proxy >/dev/null 2>&1 || die "kube-proxy runs beside Cilium"
fi
kubectl get nodes -o wide | sed 's/^/   /'
(cd "$repo" && git log --format='   %h %G? %s' | head -5)

# booted <address>: the machine there runs what cluster.yaml asks for.
booted() {
  local a=$1 sb cmdline ext ver links v
  sb=$(talosctl -n "$a" -e "$a" get securitystate -o json | jq -r '.spec.secureBoot')
  cmdline=$(talosctl -n "$a" -e "$a" read /proc/cmdline)
  ext=$(talosctl -n "$a" -e "$a" get extensions -o json | jq -rs '[.[].spec.metadata.name] | join(",")')
  ver=$(talosctl -n "$a" -e "$a" get version -o json | jq -r '.spec.version')
  note "$a: $ver secureBoot=$sb extensions=$ext"
  [ "$ver" = "$WALK_VERSION" ] || die "$a runs $ver, not $WALK_DISTRIBUTION $WALK_VERSION"
  [ "$WALK_SECUREBOOT" != true ] || [ "$sb" = true ] || die "$a runs without Secure Boot"
  if [ "$WALK_SECUREBOOT" = true ]; then
    for v in STATE EPHEMERAL; do
      [ "$(volume "$a" "$v" encryptionProvider)" = luks2 ] || die "$v on $a isn't encrypted"
    done
  fi
  links=$(talosctl -n "$a" -e "$a" get links -o json | jq -rs '[.[].spec.alias // empty] | sort | join(",")')
  [ "$links" = lan,storage ] || die "$a has these names for its links, not lan and storage: $links"
  [[ "$cmdline" == *thyra.walkthrough=1* ]] || die "$a lacks the schematic's kernel argument: $cmdline"
  [[ ",$ext," == *,util-linux-tools,* ]] || die "$a lacks the schematic's extension: $ext"
}
step "Check: what the machines booted"
for a in "${addrs[@]}"; do booted "$a"; done

# This takes about a minute, so only one of the parts does it.
if [ "$WALK_SECUREBOOT" = true ] && part disks; then
  step "Check: the machines' secrets can't be read from their disks"
  secret=$(yq .trustdinfo.token "$repo/.thyra/cluster-secrets.yaml")
  unreadable() {
    local a=$1 found
    # That it's in the config as it is, and that we find what isn't encrypted, or this would prove nothing.
    [ "$(talosctl -n "$a" -e "$a" get machineconfig v1alpha1 -o yaml | grep -cF "$secret")" -gt 0 ] || die "$a's config doesn't have the token"
    found=$(on_disk "$a" 0 thyra.walkthrough=1 "$secret")
    [[ "$found" == *thyra.walkthrough=1* ]] || die "$a's disk doesn't have its kernel arguments, so we can't search it"
    [[ "$found" != *"$secret"* ]] || die "$a's config can be read from its disk"
    note "$a: its disk has the kernel arguments in the clear, and its config is encrypted"
  }
  searches=()
  for a in "${addrs[@]}"; do unreadable "$a" & searches+=($!); done
  for s in "${searches[@]}"; do wait "$s"; done
fi

# zot_holds <repository>: zot has cached it, so the machines pulled through zot.
# (thyra writes its report to stderr; captured whole, so no pipe ends early.)
zot_holds() {
  local out
  out=$(cd "$repo" && thyra zot status 2>&1)
  [[ "$out" == *"$1"* ]]
}
if [ "$own_installer" = true ]; then
  step "Check: the machines pulled the installer through zot"
  run zot status 2>&1 | sed 's/^/   | /'
  zot_holds "${LAB_GATEWAY}-$registry_port/talos/installer" || die "zot doesn't hold the installer: the machines went around it"
fi

step "A second thyra bootstrap finds everything done and changes nothing"
before=$(cd "$repo" && git rev-parse HEAD)
(cd "$repo" && thyra bootstrap --yes --nodes "$WALK_NODES" --shared-iso --timeout 10m 2>&1 | sed 's/^/   | /')
[ "$(cd "$repo" && git rev-parse HEAD)" = "$before" ] || die "the second bootstrap committed"

step "8. A later change: commit, push, thyra plan, thyra sync"
cat > "$repo/machineconfig/common/sysctl.yaml" <<'EOF'
apiVersion: v1alpha1
kind: SysctlConfig
params:
  net.ipv4.tcp_keepalive_time: "601"
EOF
# One machine's own documents are in its Machine's spec.patches.
yq -i '.spec.patches += [{"apiVersion": "v1alpha1", "kind": "SysctlConfig", "params": {"net.ipv4.tcp_keepalive_probes": "7"}}]' \
  "$machines/node-1.yaml"
# Asked about partitions, the machines have photos from the start.
if [ "$WALK_ADVANCED" != start ]; then
  cat > "$repo/machineconfig/common/volumes.yaml" <<'EOF'
apiVersion: v1alpha1
kind: UserVolumeConfig
name: photos
provisioning:
  diskSelector:
    match: '!system_disk && disk.transport != "mmc"'
  minSize: 1GB
  maxSize: 1GB
EOF
  # One that's encrypted as well. The TPM hands out no keys once a machine has started, so it waits for
  # the restart in step 11.
  [ "$WALK_SECUREBOOT" != true ] || cat >> "$repo/machineconfig/common/volumes.yaml" <<'EOF'
---
apiVersion: v1alpha1
kind: UserVolumeConfig
name: letters
provisioning:
  diskSelector:
    match: '!system_disk && disk.transport != "mmc"'
  minSize: 500MB
encryption:
  provider: luks2
  keys:
    - slot: 0
      tpm:
        checkSecurebootStatusOnEnroll: true
EOF
fi
commit "walkthrough: a sysctl, one for node-1 alone, and a volume"
before=$(boots)
run plan
run sync --yes
[ "$(boots)" = "$before" ] || die "a machine restarted for these changes"
a1=$(address node-1)
for a in "${addrs[@]}"; do
  v=$(talosctl -n "$a" -e "$a" read /proc/sys/net/ipv4/tcp_keepalive_time)
  [ "$v" = 601 ] || die "$a has tcp_keepalive_time=$v, not 601"
  p=$(talosctl -n "$a" -e "$a" read /proc/sys/net/ipv4/tcp_keepalive_probes)
  want=9
  [ "$a" = "$a1" ] && want=7
  [ "$p" = "$want" ] || die "$a has tcp_keepalive_probes=$p, not $want"
done
note "every node has the new value; node-1 alone has its own patch"

step "Check: pods find the volume photos on every machine's other disk"
kubectl apply -f hack/lab/pods/photos.yaml
kubectl -n kube-system rollout status daemonset/photos --timeout=5m
# photos <command...>: run it in the pod on the last machine.
photos() { kubectl -n kube-system exec "$(kubectl -n kube-system get pods -l app=photos --field-selector "spec.nodeName=$last" -o name)" -- "$@"; }
[ "$(volume "$(address "$last")" u-photos parentLocation)" = /dev/sda ] || die "photos isn't on $last's other disk: $(photos df /photos)"
photos sh -c 'echo "from before" > /photos/note && sync'
if [ "$WALK_SECUREBOOT" = true ]; then
  # thyra bootstrap has encrypted it. The one that we wrote by hand isn't.
  found=$(on_disk "$(address "$last")" 2 "from before")
  if [ "$WALK_ADVANCED" = start ]; then
    [ -z "$found" ] || die "what's on photos can be read from $last's other disk"
  else
    [ -n "$found" ] || die "photos isn't encrypted, and what's on it can't be found on $last's other disk"
    note "letters, which is encrypted, is $(volume "$a1" u-letters phase) until node-1 restarts: $(volume "$a1" u-letters errorMessage)"
  fi

  step "Encryption can't be turned off on machines that run: thyra sync stops"
  git -C "$repo" rm -q machineconfig/common/encryption.yaml
  commit "walkthrough: no more encryption"
  if run sync --yes > "$WALK_DIR/decrypt.log" 2>&1; then die "thyra sync took the encryption away"; fi
  if ! unwrapped decrypt | grep -o "changes the encryption of EPHEMERAL and STATE"; then
    cat "$WALK_DIR/decrypt.log"
    die "the refusal didn't say why"
  fi
  git -C "$repo" revert --no-edit HEAD > /dev/null
  git -C "$repo" push -q origin main
  in_cluster "$WALK_NODES"
fi
if [ "$WALK_ADVANCED" = start ]; then
  talosctl -n "$a1" -e "$a1" get volumestatus
  talosctl -n "$a1" -e "$a1" ls /dev/disk/by-partlabel | grep r-osd || die "node-1 has no partition for osd"
  size=$(talosctl -n "$a1" -e "$a1" get volumestatus EPHEMERAL -o json | jq .spec.size)
  [ "$size" -le 10000000000 ] || die "Talos took $size bytes of node-1's disk, not 10 GB"
fi

if part networks ipv6; then
  step "9. A change to $last's network, with a mistake first: it goes back by itself"
  # patch <document>: one more in its Machine.
  patch() { DOC=$1 yq -i '.spec.patches += [env(DOC)]' "$machines/$last.yaml"; }
  where=$(address "$last")
  patch '{"apiVersion": "v1alpha1", "kind": "LinkConfig", "name": "lan", "up": false}'
  commit "walkthrough: a mistake that takes $last off its network"
  if run sync --yes > "$WALK_DIR/mistake.log" 2>&1; then die "thyra sync didn't notice that $last was gone"; fi
  unwrapped mistake | grep -o "so it went back to the old one. Nothing has changed" || { cat "$WALK_DIR/mistake.log"; die "$last didn't go back to its old network"; }
  yq -i 'del(.spec.patches[-1])' "$machines/$last.yaml"
  patch '{"apiVersion": "v1alpha1", "kind": "LinkConfig", "name": "storage", "addresses": [{"address": "10.6.0.33/24"}]}'
  # With a LinkConfig, Talos runs DHCP only where a document says so. The networks have one already.
  [ "$WALK_ADDRESSES" = static ] || [ "$WALK_ADVANCED" = start ] || patch '{"apiVersion": "v1alpha1", "kind": "DHCPv4Config", "name": "lan"}'
  commit "walkthrough: an address for $last on its other link"
  run sync --yes
  talosctl -n "$where" -e "$where" get addresses -o json | jq -rs '[.[].spec.address] | join(" ")' | grep "10.6.0.33/24" \
    || die "$last has no address on its other link"
  in_cluster "$WALK_NODES"

  step "10. Networks: VMs on lan and on VLAN 30, a shared address for the Kubernetes API, and Multus"
  # addresses <pods|services> <field>: what those that are called reach have, as they go in a URL.
  addresses() {
    local selector=()
    [ "$1" != pods ] || selector=(-l app=reach)
    kubectl get "$1" "${selector[@]}" -o json \
      | jq -r "[.items[] | select(.metadata.name | startswith(\"reach\")) | $2 | if test(\":\") then \"[\(.)]\" else . end] | join(\" \")"
  }
  # reach: the pod on each machine reaches those on the others, a Service by its name, and this machine.
  # The one on a machine's own network reaches the Kubernetes API's Service.
  reach() {
    local pod to ips api
    api=$(kubectl get service kubernetes -o jsonpath='{.spec.clusterIP}')
    for pod in $(kubectl -n kube-system get pods -l app=reach-host -o name); do
      kubectl -n kube-system exec "$pod" -- nc -z -w 5 "$api" 443 || return 1
    done
    # With IPv6, those are both of a pod's addresses, and both of the Service's.
    ips="$(addresses pods '.status.podIPs[].ip') $(addresses services '.spec.clusterIPs[]')"
    for pod in $(kubectl get pods -l app=reach -o name); do
      for to in $ips reach; do
        kubectl exec "$pod" -- wget -q -T 5 -O /dev/null "http://$to:8080/hostname" || return 1
      done
      [ "$own_installer" != true ] || kubectl exec "$pod" -- wget -q -T 5 -O /dev/null "http://$LAB_GATEWAY:$registry_port/v2/" || return 1
      [ "$own_installer $WALK_ADVANCED" != "true start" ] || kubectl exec "$pod" -- wget -q -T 5 -O /dev/null "http://[$six::1]:$registry_port/v2/" || return 1
    done
  }
  # encrypted: with --pod-encryption, what a pod asks a pod on another machine can't be read on the
  # lab's network. What it asks a machine itself can, which shows that we'd have seen the other.
  encrypted() {
    [ "$WALK_ENCRYPTION" = true ] || return 0
    local pod to peers capture="$WALK_DIR/pods.pcap"
    for pod in $(kubectl -n kube-system get pods -l k8s-app=cilium -o name); do
      peers=$(kubectl -n kube-system exec "$pod" -c cilium-agent -- cilium-dbg encrypt status -o json | jq '[.wireguard.interfaces[]."peer-count"] | add')
      [ "$peers" = $((WALK_NODES - 1)) ] || die "Cilium in $pod encrypts traffic to ${peers:-no} machines"
    done
    lab_sudo timeout 45 tcpdump -i "$bridge" -Z root -U -w - "udp or tcp port 8080 or tcp port 8081" > "$capture" 2> "$capture.log" &
    local tcpdump=$!
    wait_for "tcpdump listens on $bridge" 10 grep -q "listening on" "$capture.log"
    for pod in $(kubectl get pods -l app=reach -o name); do
      for to in $(addresses pods '.status.podIPs[].ip'); do
        kubectl exec "$pod" -- wget -q -T 5 -O /dev/null "http://$to:8080/hostname?asked-of-a-pod" || die "$pod doesn't reach $to"
      done
      for to in $(kubectl -n kube-system get pods -l app=reach-host -o jsonpath='{.items[*].status.podIP}'); do
        kubectl exec "$pod" -- wget -q -T 5 -O /dev/null "http://$to:8081/hostname?asked-of-a-machine" || die "$pod doesn't reach $to"
      done
    done
    wait "$tcpdump" || true
    grep -qa "asked-of-a-machine" "$capture" || { cat "$capture.log"; die "tcpdump didn't see what a pod asked another machine"; }
    ! grep -qa "asked-of-a-pod" "$capture" || die "the traffic between pods isn't encrypted"
    [ "$(tcpdump -nr - "udp port 51871" < "$capture" 2> /dev/null | wc -l)" -gt 0 ] || die "nothing went through WireGuard"
    note "the traffic between pods on different machines is encrypted"
  }
  api_at() { kubectl --server "https://$1:6443" get --raw /readyz; }
  kubectl apply -f hack/lab/pods/reach.yaml
  kubectl rollout status daemonset/reach --timeout=5m
  kubectl -n kube-system rollout status daemonset/reach-host --timeout=5m
  wait_for "pods reach each other, a Service, and this machine" 120 reach
  encrypted
  if [ "$WALK_ADVANCED" = start ]; then
    kubectl get pods -l app=reach -o json | jq -r '.items[] | "   \(.spec.nodeName): \([.status.podIPs[].ip] | join(" "))"'
    [ "$(kubectl get pods -l app=reach -o json | jq '[.items[].status.podIPs | length] | unique | join(" ")' -r)" = 2 ] || die "the pods don't have both an IPv4 and an IPv6 address"
    [ "$(kubectl get service reach -o json | jq '.spec.clusterIPs | length')" = 2 ] || die "the Service doesn't have both an IPv4 and an IPv6 address"
    kubectl exec daemonset/reach -- nslookup -type=aaaa reach.default.svc.cluster.local. | grep -F "$(kubectl get service reach -o jsonpath='{.spec.clusterIPs[1]}')" \
      || die "the Service has no IPv6 address in DNS"
    in_kubernetes
    note "machines, pods, and Services have both an IPv4 and an IPv6 address"
  fi
  if [ "$WALK_PART" = ipv6 ]; then
    for a in "${addrs[@]}"; do
      has=$(talosctl -n "$a" -e "$a" get addresses -o json | jq -rs '[.[].spec.address | select(test("^'"$six"'"))] | sort | join(" ")')
      note "$a: $has"
      [ "$(wc -w <<< "$has")" -ge 2 ] || die "$a hasn't made up an address from what the router announces, so this doesn't show that Kubernetes leaves it out"
    done
    # A name with both kinds of address on the internet, which we only reach over IPv4.
    kubectl exec daemonset/reach -- wget -q -T 10 -O /dev/null http://dl-cdn.alpinelinux.org/alpine/ || die "a pod doesn't get to the internet over IPv4 when there's no IPv6 there"
  fi

  if [ "$WALK_ADVANCED" = later ]; then
    names+=("$last")
    before=$(boots)
    token=$(kubectl exec daemonset/reach -- cat /var/run/secrets/kubernetes.io/serviceaccount/token)
    start networks bootstrap --advanced --nodes "$WALK_NODES"
    finish networks

    # What it says is left to do.
    if [ "$WALK_CNI" = cilium ]; then
      note "Cilium's new values, with the CLI and the version that installed it"
      job=$(yq 'select(.kind == "Job") | .spec.template.spec.containers[0]' "$repo/bootstrap/10-cilium.yaml")
      yq 'select(.kind == "ConfigMap") | .data["values.yaml"]' "$repo/bootstrap/10-cilium.yaml" > "$WALK_DIR/cilium-values.yaml"
      image=$(yq .image <<< "$job")
      # A download from the registry is cut short now and then.
      for _ in 1 2 3; do "$CONTAINER_CLI" pull -q "$image" && break; sleep 10; done
      "$CONTAINER_CLI" run --rm --network host --entrypoint cilium -e KUBECONFIG=/kubeconfig \
        -v "$KUBECONFIG:/kubeconfig:ro" -v "$WALK_DIR/cilium-values.yaml:/values.yaml:ro" "$image" \
        upgrade "$(yq '.command[] | select(test("^--version="))' <<< "$job")" --values /values.yaml
      kubectl -n kube-system rollout restart daemonset/cilium
      kubectl -n kube-system rollout status daemonset/cilium --timeout=10m
      wait_for "pods still reach each other, a Service, and this machine" 120 reach
    fi
    run sync --yes
    if [ "$WALK_CNI" = flannel ]; then
      kubectl -n kube-system rollout restart daemonset/kube-flannel
      kubectl -n kube-system rollout status daemonset/kube-flannel --timeout=5m
    fi
    wait_for "pods reach each other, a Service, and this machine on the new networks" 120 reach
    wait_for "the Kubernetes API answers at $shared" 60 api_at "$shared"

    ENDPOINT="https://$shared:6443" yq -i '.spec.endpoint = strenv(ENDPOINT)' "$cluster"
    commit "walkthrough: the control plane nodes' shared address as the endpoint"
    run sync --yes
    run kubeconfig --out .thyra/kubeconfig
    [ "$(boots)" = "$before" ] || die "a machine restarted for its networks"
    [ "$(jq -n --arg token "$token" '{apiVersion: "authentication.k8s.io/v1", kind: "TokenReview", spec: {$token}}' \
      | kubectl create -f - -o jsonpath='{.status.authenticated}')" = true ] || die "the API server turns down the tokens that pods have"
    note "the API server still accepts a pod's token from before"
    wait_for "pods still reach each other, a Service, and this machine" 120 reach
  fi

  [ "$(yq .spec.endpoint "$cluster")" = "https://$shared:6443" ] || die "cluster.yaml's endpoint isn't the shared address"
  in_cluster "$WALK_NODES"
  for a in "${addrs[@]}"; do
    links=$(talosctl -n "$a" -e "$a" get links -o json | jq -rs '[.[].metadata.id] | join(" ")')
    has=$(talosctl -n "$a" -e "$a" get addresses -o json | jq -rs '[.[].metadata.id] | join(" ")')
    note "$a: $has"
    for l in br-lan iot br-iot; do [[ " $links " == *" $l "* ]] || die "$a has no $l: $links"; done
    [[ " $has " == *" br-lan/$a/24 "* && "$has" == */10.6.0.* ]] || die "$a isn't on br-lan and storage: $has"
  done
  # With addresses on two networks, both would take whichever comes first.
  nodes=$(kubectl get nodes -o json | jq -r '[.items[].status.addresses[] | select(.type == "InternalIP").address | select(test(":") | not)] | sort | join(" ")')
  [ "$nodes" = "$(printf '%s\n' "${addrs[@]}" | sort | xargs)" ] || die "Kubernetes has other addresses for the machines: $nodes"
  ! talosctl -n "$(address node-1)" etcd members | grep -F 10.6.0. || die "etcd uses storage"

  # Multus as it comes, at its latest release, though with more memory than the 50 MB that its
  # daemon would be stopped at.
  curl -fsSL --retry 5 "https://raw.githubusercontent.com/k8snetworkplumbingwg/multus-cni/$MULTUS_VERSION/deployments/multus-daemonset-thick.yml" \
    | TAG=$MULTUS_VERSION-thick yq '(select(.kind == "DaemonSet") | .spec.template.spec) |=
        ((.containers[0], .initContainers[0]).image |= sub("snapshot-thick$", strenv(TAG)) | .containers[0].resources.limits.memory = "300Mi")' \
    | kubectl apply -f -
  kubectl -n kube-system rollout status daemonset/kube-multus-ds --timeout=5m
  # A pod that starts before Multus has put its file there only gets the cluster's network.
  multus_ready() { for a in "${addrs[@]}"; do talosctl -n "$a" -e "$a" ls /etc/cni/net.d | grep 00-multus.conf || return 1; done; }
  wait_for "Multus is set up on every machine" 60 multus_ready
  # guest_answers: the pod in place of a VM has addresses of its own on lan and on VLAN 30, where this
  # machine reaches it, and is on the cluster's network as well.
  guest_answers() {
    curl -fsS -m 5 "http://$guest:8080/hostname" && curl -fsS -m 5 http://10.30.0.60:8080/hostname \
      && kubectl exec deployment/guest -- wget -q -T 5 -O /dev/null http://reach:8080/hostname
  }
  sed "s/10\.5\.0\./${LAB_GATEWAY%.*}./" hack/lab/pods/guest.yaml | kubectl apply -f -
  kubectl rollout status deployment/guest --timeout=5m \
    || { kubectl describe pods -l app=guest | tail -n 30; kubectl -n kube-system logs daemonset/kube-multus-ds --tail=30; die "the pod in place of a VM doesn't start"; }
  wait_for "a pod in place of a VM answers on lan and on VLAN 30" 120 guest_answers
  wait_for "pods still reach each other, a Service, and this machine with Multus" 120 reach
  encrypted # also with the machines' addresses on a bridge
fi

if [ "$WALK_UPGRADE" = true ]; then
  step "11. An upgrade from $WALK_VERSION to $newest: a new version in cluster.yaml, and thyra sync"
  # Its installer lives in zot itself, as thyra init offers with a cache: thyra pushes it with
  # zot's admin login, the machines pull it with theirs.
  VERSION=$newest INSTALLER="$LAB_GATEWAY:$zot_port/talos/installer-2" yq -i '.spec.os.version = strenv(VERSION) |
    .spec.os.schematic.customization.extraKernelArgs += ["thyra.walkthrough=upgraded"] |
    .spec.os.installer = strenv(INSTALLER)' "$cluster"
  # The kernel may be another one, and the extensions have to be built for it.
  [ "$WALK_DISTRIBUTION" = talos ] || EXTENSIONS=$newest_extensions yq -i '.spec.os.extensionsVersion = strenv(EXTENSIONS)' "$cluster"
  run os installer
  commit "walkthrough: upgrade to $newest"
  run plan
  run sync --yes
  WALK_VERSION=$newest
  for a in "${addrs[@]}"; do
    booted "$a"
    cmdline=$(talosctl -n "$a" -e "$a" read /proc/cmdline)
    [[ "$cmdline" == *thyra.walkthrough=upgraded* ]] || die "$a did not boot the second installer: $cmdline"
    [ "$WALK_SECUREBOOT $WALK_ADVANCED" != "true later" ] || [ "$(volume "$a" u-letters 'phase + " " + .spec.encryptionProvider')" = "ready luks2" ] \
      || die "letters isn't there and encrypted on $a: $(volume "$a" u-letters errorMessage)"
  done
  in_cluster "$WALK_NODES"
  wait_for "a pod on $last still finds what was on its other disk" 120 photos grep "from before" /photos/note
  zot_holds "talos/installer-2" || die "zot doesn't hold the upgrade's installer"
  note "the upgrade's installer lived in zot, pushed there by thyra os installer"
  # What zot's web UI shows: the installer is signed, by a key zot trusts.
  repo2="talos/installer-2/$(cd "$repo" && thyra os schematic --id)"
  signatures=$(curl -fsS -G --noproxy '*' --cacert "$repo/.thyra/ca/ca.crt" \
    -u "admin:$(cat "$repo/.thyra/zot/admin-password")" "https://$LAB_GATEWAY:$zot_port/v2/_zot/ext/search" \
    --data-urlencode "query={ExpandedRepoInfo(repo:\"$repo2\"){Images{Tag IsSigned SignatureInfo{IsTrusted}}}}")
  jq -e '.data.ExpandedRepoInfo.Images | length > 0 and all(.IsSigned and any(.SignatureInfo[]; .IsTrusted))' \
    <<< "$signatures" > /dev/null || die "zot doesn't show the installer as signed with thyra's key: $signatures"
  note "zot shows it as signed, with the key in .thyra/image-signing"
fi

if [ "$WALK_UPGRADE" = true ]; then
  if [ "$WALK_TUPPR" = true ]; then by=tuppr; else by="talosctl upgrade-k8s"; fi
  step "Kubernetes, from $WALK_KUBERNETES to a newer one: thyra sync leaves it alone, and $by upgrades it"
  # The version and tuppr are those that thyra init writes for a new cluster. Flux would install tuppr.
  git init -q -b main "$WALK_DIR/flux"
  thyra init "$WALK_DIR/flux" --yes --distribution "$WALK_DISTRIBUTION" --installer "$installer" --thyra-url "https://$LAB_GATEWAY:8443" \
    --flux-operator --repo-url https://git.example.com/walkthrough.git > "$WALK_DIR/flux.log" 2>&1 || { cat "$WALK_DIR/flux.log"; die "thyra init failed"; }
  kubernetes=$(yq .spec.kubernetesVersion "$WALK_DIR/flux/cluster.yaml")
  # kubelets <version>: the version that every machine runs.
  kubelets() { kubectl get nodes -o json | jq -e --arg v "$1" 'all(.items[].status.nodeInfo.kubeletVersion; . == $v)' > /dev/null; }

  VERSION=$kubernetes yq -i '.spec.kubernetesVersion = strenv(VERSION)' "$cluster"
  commit "walkthrough: Kubernetes $kubernetes"
  run sync --yes
  kubelets "$WALK_KUBERNETES" || die "thyra sync upgraded Kubernetes: $(kubectl get nodes)"

  if [ "$WALK_TUPPR" = true ]; then
    tuppr="$WALK_DIR/flux/infrastructure/system/tuppr"
    chart() { yq "select(.kind == \"OCIRepository\") | .spec.$1" "$tuppr/controller/helm-release.yaml"; }
    kubectl apply -f "$tuppr/controller/namespace.yaml"
    helm install tuppr "$(chart url)" --version "$(chart ref.tag)" --namespace system-upgrade --wait --timeout 10m
    wait_for "tuppr takes a KubernetesUpgrade" 120 kubectl apply -f "$tuppr/config/kubernetes-upgrade.yaml"
    upgraded() {
      [ "$(kubectl get kubernetesupgrade kubernetes -o jsonpath='{.status.phase}')" != Completed ] || return 0
      kubectl get kubernetesupgrade kubernetes -o yaml
      kubectl -n system-upgrade get pods
      kubectl -n system-upgrade logs deployment/tuppr --tail=30
      kubectl -n system-upgrade logs -l app.kubernetes.io/part-of=tuppr --tail=30
      return 1
    }
    wait_for "tuppr has upgraded Kubernetes to $kubernetes" 1500 upgraded
  else
    timeout 25m talosctl -n "$(address node-1)" upgrade-k8s --to "$kubernetes"
  fi
  kubelets "$kubernetes" || die "a machine is left on another Kubernetes: $(kubectl get nodes)"
  in_cluster "$WALK_NODES"
fi

if [ "$WALK_UPGRADE" = true ]; then
  step "12. One machine's own extension: thyra os extensions add --machine, and thyra sync reinstalls it alone"
  run os extensions add binfmt-misc --machine "$last" --yes
  [ "$(yq '.spec.extensions[0]' "$machines/$last.yaml")" = siderolabs/binfmt-misc ] \
    || die "$last's Machine doesn't list siderolabs/binfmt-misc"
  commit "walkthrough: binfmt-misc for $last alone"
  # module_loaded <address> <module>
  module_loaded() { talosctl -n "$1" -e "$1" read /proc/modules | grep "^$2 "; }
  run plan
  run sync --yes
  for f in "$machines"/*.yaml; do
    n=$(basename "$f" .yaml)
    a=$(address "$n")
    ext=$(talosctl -n "$a" -e "$a" get extensions -o json | jq -rs '[.[].spec.metadata.name] | join(",")')
    if [ "$n" = "$last" ]; then
      [[ ",$ext," == *,binfmt-misc,* ]] || die "$n doesn't run binfmt-misc: $ext"
      [[ ",$ext," == *,util-linux-tools,* ]] || die "$n lost the cluster's extension: $ext"
      # Its kernel module only loads if it was built for the kernel that the machine runs.
      wait_for "$n's kernel has loaded the module of binfmt-misc" 60 module_loaded "$a" binfmt_misc
    else
      [[ ",$ext," != *,binfmt-misc,* ]] || die "$n runs binfmt-misc, which only $last should: $ext"
    fi
  done
  run os extensions list 2>&1 | sed 's/^/   | /'
  note "$last alone runs binfmt-misc, from an installer of its own"
fi

if part machines; then
  step "13. Install a machine again: thyra node replace $last --reboot"
  # The machine gets a new token, and Thyra writes the ISO with it to its boot medium first. The VMs boot
  # their ISO from a CD, which nobody can write to, so this one gets a boot medium of its own: an mmc disk.
  at=$(address "$last")
  mmc=$(mmc_of "$at")
  [ -n "$mmc" ] || die "$last has no mmc disk"
  # A blank disk is only written when named.
  (cd "$repo" && thyra node flash "$last" --in-place --disk "$mmc" --confirm "$mmc" 2>&1 | sed 's/^/   | /')
  mv "$cd_iso" "$WALK_DIR/shared.iso"
  truncate -s 1M "$cd_iso"
  # Real firmware goes on to the boot medium when the disk has nothing to start. A VM's sticks
  # to its entry for that disk, so it gets back what it knew when it was new. QEMU reads the
  # file as the VM starts again.
  lab_sudo cp "$firmware.new" "$firmware"
  last_spec() { yq -o json '.spec' "$machines/$last.yaml" | jq -S 'del(.tokenSha256)'; }
  last_token() { yq '.spec.tokenSha256' "$machines/$last.yaml"; }
  before=$(last_spec) token=$(last_token) flashed=$(cat "$repo/.thyra/nodes/$last.token")
  # On some hosts, a VM's firmware doesn't find the mmc disk, however often it starts. Its launcher gives it the CD
  # while its disk is blank, so the machine then gets the same ISO there. The firmware tries every disk before the network,
  # which takes it 8 minutes.
  lost() { lab_sudo grep -ac ">>Start PXE over IPv4" "$vms/$(vm_name "$at").log" || true; }
  # or_cd <name> <pattern>: wait until it says so, or is over, with the CD if it needs that.
  or_cd() {
    until grep -q "$2" "$WALK_DIR/$1.log" || is_over "$1"; do
      reply "$1" || sleep 5
      [ "$(lost)" -gt "$seen" ] || continue
      note "the firmware of $last's VM doesn't find its mmc disk, so we give it the same ISO as a CD"
      vm "$at" poweroff
      sleep 5
      cp "$repo/.thyra/iso/$last-$WALK_VERSION.iso" "$cd_iso"
      vm "$at" poweron
      break
    done
  }
  seen=$(lost)
  start replace node replace "$last" --reboot --yes --timeout 40m
  until_it replace "== Boot 1 machine"
  or_cd replace "Found $last at"
  finish replace
  settled replace "$last"
  served $((WALK_NODES + 1))
  [ "$(last_spec)" = "$before" ] || die "$last's Machine changed: $(diff <(echo "$before") <(last_spec))"
  [ "$(last_token)" != "$token" ] || die "$last still has its old token"
  [ "$(cat "$repo/.thyra/nodes/$last.token")" != "$flashed" ] || die "$last still has the token that was on its boot medium"
  said replace "photos is already on sda, and keeps what's on it"
  wait_for "a pod on $last still finds what was on its other disk" 120 photos grep "from before" /photos/note
  in_cluster "$WALK_NODES"
  booted "$spare"
  [ "$(talosctl -n "$spare" -e "$spare" read /proc/sys/net/ipv4/tcp_keepalive_time)" = 601 ] || die "$last runs without the later change"
  note "$last is back, with a new token and the settings it had"

  step "A boot medium that comes first: it asks Thyra, which isn't running, and starts the disk"
  # console <what>: how often the machine's boot medium has said so.
  console() { lab_sudo grep -acF "[thyra] $1" "$vms/$(vm_name "$at").log" || true; }
  # called: how often it has gone by the name that it has on its boot medium.
  called() { lab_sudo grep -acF "$last-boot-iso" "$vms/$(vm_name "$at").log" || true; }
  isos=$(called)
  asked() { [ "$(console "Thyra doesn't answer, so we start the disk")" -gt "$starts" ]; }
  # on_medium: it has asked the Thyra that waits for it.
  on_medium() { grep -q "$last has started from its boot medium" "$WALK_DIR/medium.log" 2> /dev/null; }
  back() {
    (cd "$repo" && thyra node list --output json) | jq -e --arg v "$WALK_VERSION" 'all(.[]; .state == "Ready" and .plan == "none" and .talos == $v)' > /dev/null
  }
  starts=$(console "Thyra doesn't answer, so we start the disk")
  lab_sudo cp "$firmware" "$firmware.keys"
  # Without powercycle, Talos may start itself again without the firmware.
  talosctl -n "$at" -e "$at" reboot --mode powercycle --wait --timeout 5m > "$WALK_DIR/reboot.log" 2>&1 || tail -5 "$WALK_DIR/reboot.log"
  # On a busy host, a VM's firmware now and then doesn't see the mmc disk. It then forgets it, and puts it last
  # when it's there again. So for another try, it has to get back what it knew before.
  # afresh <file>: start the VM again, with its firmware as it was.
  afresh() {
    vm "$at" poweroff
    sleep 5
    lab_sudo cp "$1" "$firmware"
    vm "$at" poweron
  }
  # locked: how often its TPM has kept the key to its disk. It should do that without our Secure Boot
  # keys, which firmware as good as new only gets from the ISO. If it starts the disk instead, we give it the
  # firmware from before all this, which has them.
  locked() { lab_sudo grep -acF "sealing policy digest does not match" "$vms/$(vm_name "$at").log" || true; }
  back_or_locked() { [ "$(locked)" -gt "$locks" ] || back; }
  # Not ours to fix, as long as the ISO never started.
  never_started() { [ "$(called)" = "$isos" ] || die "$last started from its boot medium, and didn't ask Thyra what to do"; }
  for _ in 1 2 3; do
    ! asked || break
    never_started
    note "$last's VM didn't start from its boot medium, so we try again"
    locks=$(locked)
    afresh "$firmware.new"
    wait_for "$last is back, or can't unlock its disk" 600 back_or_locked
    [ "$(locked)" -gt "$locks" ] || continue
    note "$last started from its disk without our Secure Boot keys, so it can't unlock it: it gets them back"
    afresh "$firmware.keys"
    wait_for "$last is back" 600 back
  done
  if asked; then
    lab_sudo cp "$firmware" "$firmware.medium" # it has the mmc disk first
    lab_sudo grep -aF '[thyra]' "$vms/$(vm_name "$at").log" | tail -4 | sed 's/^/   | /'
    in_cluster "$WALK_NODES"
    booted "$at"

    step "Install it again from there, though it's off: thyra node replace $last"
    before=$(last_spec) token=$(last_token) wipes=$(console "Wiping ")
    # Its pod may still be starting. The power goes right after, so it has to be on the disk by then.
    wait_for "a pod on $last writes to its other disk" 120 photos sh -c 'echo "from before that" > /photos/note && sync'
    vm "$at" poweroff
    wait_for "$last doesn't answer" 60 bash -c "! timeout 5 talosctl -n $at -e $at version"
    start medium node replace "$last" --timeout 40m
    until_it medium "== Boot 1 machine"
    isos=$(called) seen=$(lost)
    vm "$at" poweron
    for _ in 1 2 3 4 5; do
      # Its Talos only answers once it has started from its disk.
      for _ in $(seq 40); do
        ! on_medium || break 2
        ! is_over medium || break
        ! timeout 5 talosctl -n "$at" -e "$at" version > /dev/null 2>&1 || break
        sleep 5
      done
      if [ "$(called)" -gt "$isos" ]; then
        lab_sudo grep -aF '[thyra]' "$vms/$(vm_name "$at").log" | tail -8
        tail -20 "$repo/.thyra/state/thyra.log"
        die "$last started from its boot medium, and thyra node replace didn't hear of it"
      fi
      note "$last's VM didn't start from its boot medium, so we try again"
      seen=$(lost)
      afresh "$firmware.medium"
    done
  fi
  if ! asked; then
    never_started
    note "SKIPPED: the firmware of $last's VM doesn't find its mmc disk on this host, and starts the other one"
  elif ! on_medium; then
    ! is_over medium || { show medium; die "thyra node replace $last stopped early"; }
    printf '\003' >&"$keyboard" # Ctrl-C
    wait_for "thyra node replace has stopped" 60 is_over medium
    [ -z "$(git -C "$repo" status --porcelain)" ] || die "thyra node replace changed something before $last was there: $(git -C "$repo" status --short)"
    note "SKIPPED: the firmware of $last's VM doesn't find its mmc disk any more, and starts the other one"
    wait_for "$last is back from its disk" 600 back
  else
    or_cd medium "Found $last at"
    finish medium
    [ "$(console "Wiping ")" = $((wipes + 1)) ] || die "$last was wiped $(($(console "Wiping ") - wipes)) times"
    [ "$(last_spec)" = "$before" ] || die "$last's Machine changed: $(diff <(echo "$before") <(last_spec))"
    [ "$(last_token)" = "$token" ] || die "$last has a new token, and its boot medium the old one"
    served $((WALK_NODES + 2))
    wait_for "a pod on $last still finds what was on its other disk" 120 photos grep "from before that" /photos/note
    in_cluster "$WALK_NODES"
    booted "$at"
    note "$last is back again, from the same boot medium"
  fi
  mv -f "$WALK_DIR/shared.iso" "$cd_iso"
fi

if part networks disks; then
  step "14. A machine leaves for good: thyra node remove $last"
  # DHCP may have given its address to another machine by then, which mustn't go in its place.
  OTHER=$(address "node-$first") yq -i '.spec.address = strenv(OTHER)' "$machines/$last.yaml"
  if run node remove "$last" --yes > "$WALK_DIR/moved.log" 2>&1; then
    die "thyra node remove $last went on with node-$first's address"
  fi
  grep "another machine has its address" "$WALK_DIR/moved.log" || { cat "$WALK_DIR/moved.log"; die "the refusal didn't say why"; }
  git -C "$repo" checkout -q -- machineconfig
  in_cluster "$WALK_NODES"
  run node remove "$last" --yes
  # It switched itself off, and the VM's launcher starts whatever goes off.
  vm "$spare" poweroff
  in_cluster "$first"
  [ "$(cd "$repo" && git status --porcelain && git rev-parse HEAD)" = "$(cd "$repo" && git rev-parse origin/main)" ] \
    || die "thyra node remove left something uncommitted, or not pushed"
fi

if part disks; then
  step "15. Rewrite a boot medium in place: thyra node flash --in-place"
  note "a blank mmc disk stands in for an eMMC"
  mmc=$(mmc_of "$a1")
  [ -n "$mmc" ] || die "node-1 has no mmc disk"
  # A blank disk is only written when named; the second run finds the ISO by itself.
  (cd "$repo" && thyra node flash node-1 --in-place --disk "$mmc" --confirm "$mmc" 2>&1 | sed 's/^/   | /')
  (cd "$repo" && thyra node flash node-1 --in-place --confirm "$mmc" 2>&1 | sed 's/^/   | /')
  vols=$(talosctl -n "$a1" -e "$a1" get discoveredvolumes -o json)
  jq -e --arg d "/dev/$mmc" 'select(.spec.dev_path == $d and .spec.name == "iso9660")' <<<"$vols" > /dev/null \
    || die "node-1's $mmc holds no ISO after thyra node flash --in-place"
  flashes=$(kubectl -n kube-system get jobs -l app.kubernetes.io/name=thyra-flash -o name | grep -- '-node-1-' || true)
  [ "$(wc -l <<<"$flashes")" -eq 2 ] || die "thyra node flash didn't leave its two jobs: $flashes"
  for job in $flashes; do
    kubectl -n kube-system wait --for=condition=complete --timeout=1m "$job"
    [[ "$(kubectl -n kube-system logs "$job")" == *"$mmc holds the image"* ]] || die "the log of $job doesn't say that it went well"
  done
  # It refuses the system disk.
  sys=$(talosctl -n "$a1" -e "$a1" get systemdisk -o json | jq -r '.spec.diskID')
  if (cd "$repo" && thyra node flash node-1 --in-place --disk "$sys" --confirm "$sys" > "$WALK_DIR/flash-refused.log" 2>&1); then
    die "thyra node flash --in-place wrote the system disk $sys"
  fi
  [[ "$(unwrapped flash-refused)" == *[Ww]"e won't write to $sys, since it has Talos"* ]] || { cat "$WALK_DIR/flash-refused.log"; die "the refusal didn't say why"; }
  note "node-1's $mmc holds its ISO; the system disk $sys was refused"

  step "16. A machine has an old install on another disk: Thyra says that it stopped"
  # The machine that left, new again but for its SD card. That gets the partition table of node-1's
  # disk, which is what Talos knows an install by, and has to be larger than that disk.
  lab_sudo truncate -s 16G "$vms/$(vm_name "$spare")-1.disk"
  lab_sudo dd if="$vms/$(vm_name "$a1")-0.disk" of="$vms/$(vm_name "$spare")-1.disk" bs=1M count=1 conv=notrunc status=none
  lab_sudo cp "$firmware.new" "$firmware"
  start stopped node add extra --yes --shared-iso --timeout 40m
  until_it stopped "== Boot 1 machine"
  vm "$spare" poweron
  until_it stopped "stopped, since there's an old install on one of its disks"
  printf '\003' >&"$keyboard" # Ctrl-C
  wait_for "thyra node add has stopped" 60 is_over stopped
  vm "$spare" poweroff
fi

if part networks; then
  step "17. All is lost but git and a backup: thyra restore, and thyra bootstrap --restore-etcd"
  backup="$WALK_DIR/backup.age" passphrase="only for the walkthrough"
  kubectl create configmap before-the-backup
  run backup "$backup" <<< "$passphrase"
  kubectl create configmap after-the-backup
  blank_mmc "$a1" # the ISO from step 15
  for n in $(seq -f 'node-%g' "$first" -1 1); do
    lab_sudo cp "$firmware.new" "$vms/$(vm_name "$(address "$n")")-flash1.img" # see step 13
    run node reset "$n" --graceful=false --reboot --yes
  done
  if [ "$own_installer" = true ]; then
    run zot down
    # Without an upgrade, the installer is in our registry rather than in zot.
    if [ "$WALK_UPGRADE" != true ]; then
      kill "$(cat "$WALK_DIR/registry.pid")"
      wait_for "the registry has stopped" 30 bash -c "! curl -fs http://127.0.0.1:$registry_port/v2/"
      start_registry
    fi
  fi

  # Another computer has nothing but a clone: no keys, ISOs, or images.
  git clone -q "$WALK_DIR/remote.git" "$WALK_DIR/clone"
  repo="$WALK_DIR/clone" machines="$WALK_DIR/clone/machineconfig/machines"
  git -C "$repo" config user.name "Walkthrough" && git -C "$repo" config user.email walkthrough@example.com
  run restore "$backup" <<< "$passphrase"
  snapshot=$(cd "$repo" && echo .thyra/snapshots/*.snapshot)
  start restored bootstrap --restore-etcd "$snapshot" --timeout 40m
  finish restored
  said restored "Kubernetes is back to how it was when the snapshot was created"
  export TALOSCONFIG="$repo/.thyra/talosconfig" KUBECONFIG="$repo/.thyra/kubeconfig"
  in_cluster "$first"
  kubectl get configmap before-the-backup
  ! kubectl get configmap after-the-backup 2> /dev/null || die "that's not etcd from the backup"
  kubectl -n kube-system rollout status daemonset/photos --timeout=5m
  for a in $(cd "$machines" && for f in *.yaml; do yq '.spec.address' "$f"; done); do booted "$a"; done
  if run bootstrap --restore-etcd "$snapshot" --yes > "$WALK_DIR/restored-again.log" 2>&1; then die "it restored etcd over one that runs"; fi
  [[ "$(unwrapped restored-again)" == *"tcd is still running on node-1"* ]] || { cat "$WALK_DIR/restored-again.log"; die "the refusal didn't say why"; }
  # The machines are new, so Multus had to put its file there again, and a pod may have been faster (step
  # 10). If the pod in place of a VM has its networks and doesn't answer, that's something else.
  mapfile -t addrs < <(cd "$machines" && for f in *.yaml; do yq '.spec.address' "$f"; done)
  wait_for "Multus is set up on every machine again" 120 multus_ready
  wait_for "the pod in place of a VM runs" 120 kubectl exec deployment/guest -- true
  kubectl exec deployment/guest -- ip -o -4 addr | sed 's/^/   | /'
  if ! kubectl exec deployment/guest -- ip -o -4 addr | grep -F " $guest/" > /dev/null; then
    note "it started before Multus was there, so it only has the cluster's network: we start it again"
    kubectl delete pod -l app=guest
    kubectl rollout status deployment/guest --timeout=5m
  fi
  note "the cluster is back as it was at the backup"
fi

step "Done"
if part networks ipv6; then
  wait_for "the pods still reach each other, a Service, and this machine" 120 reach
  wait_for "the pod in place of a VM still answers on lan and on VLAN 30" 120 guest_answers
fi
run plan
note "The cluster is up. 'just lab walkthrough destroy' removes it."
