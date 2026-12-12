#!/usr/bin/env bash
# just lab walkthrough: set up a whole cluster the way `just help` tells a new user to,
# with Secure Boot on, against Talos VMs.
#
# Where `just lab up` and `just lab e2e` drive Thyra's binary with settings of their own,
# this runs the recipes themselves, in a scratch copy of this checkout that plays the
# user's cluster repository: just talos keys, just cluster init, just thyra init, ca,
# password, image and local, just talos installer, just node iso, a signed commit,
# just thyra unlock, just cluster bootstrap, just thyra sync. The only things a user
# would do by hand and this does for them are editing files and powering machines on.
#
# The VMs have UEFI firmware in setup mode and a TPM (swtpm), so the boot ISO enrols the
# Secure Boot keys the way real firmware does, and every node must report
# `secureBoot: true` in the end.
#
# Needs Linux with KVM, QEMU with OVMF, swtpm, talosctl, just, go, crane, yq, jq, git,
# openssl, zstd, kubectl and a container engine. Settings: WALK_NODES (3), WALK_SECUREBOOT
# (true), WALK_UPGRADE (true: also roll out a second signed installer), and the lab's
# LAB_MEMORY, LAB_CPUS, LAB_CIDR and LAB_GATEWAY.
source hack/lab/lib.sh

WALK_NODES=${WALK_NODES:-3}
WALK_SECUREBOOT=${WALK_SECUREBOOT:-true}
WALK_UPGRADE=${WALK_UPGRADE:-true}
WALK_NAME=${WALK_NAME:-walk}
WALK_DIR="$PWD/build/walkthrough"
# The VMs' state: a short path, because swtpm's control socket lives under it and a unix
# socket path may be at most 107 characters.
WALK_STATE=${WALK_STATE:-/tmp/thyra-walkthrough}
repo="$WALK_DIR/repo"
registry_port=5000
# Thyra runs in a container, so it reaches the repository and the registry at the host's
# own address, not at localhost.
host_ip=$(ip -4 -o route get 1.1.1.1 | sed -n 's/.* src \([0-9.]*\).*/\1/p')

step() { printf '\n\033[1m== %s\033[0m\n' "$*"; }
note() { printf '   %s\n' "$*"; }
# run <just arguments...>: a recipe, run in the user's repository, shown as they'd type it.
run() {
  printf '   $ just %s\n' "$*"
  (cd "$repo" && just "$@")
}
# wait_for <what> <seconds> <command...>: poll until the command succeeds.
wait_for() {
  local what=$1 limit=$2 start=$SECONDS
  shift 2
  until "$@" > /dev/null 2>&1; do
    [ $((SECONDS - start)) -lt "$limit" ] || die "gave up waiting for $what after ${limit}s"
    sleep 5
  done
  note "$what (after $((SECONDS - start))s)"
}
commit() {
  (cd "$repo" && git add -A && git commit -q -S -m "$1" && git push -q origin main)
  note "signed commit pushed: $1"
}

if [ "${1:-}" = destroy ]; then
  "${CONTAINER_CLI}" rm -f thyra > /dev/null 2>&1 || true
  for p in "$WALK_DIR"/*.pid; do
    [ ! -f "$p" ] || kill "$(cat "$p")" 2> /dev/null || true
  done
  if [ -d "$WALK_STATE/$WALK_NAME" ]; then
    lab_sudo talosctl cluster destroy --name "$WALK_NAME" --state "$WALK_STATE"
  fi
  lab_sudo rm -rf "$WALK_DIR" "$WALK_STATE"
  echo "The walkthrough is gone."
  exit
fi

[ "$(uname -s)" = Linux ] || die "the walkthrough needs Linux with KVM"
[ -w /dev/kvm ] || die "/dev/kvm is missing or not writable"
for t in talosctl just go crane yq jq git openssl zstd kubectl curl; do require_tool "$t" "see README.md, Test lab"; done
require_tool "qemu-system-$([ "$LAB_ARCH" = amd64 ] && echo x86_64 || echo aarch64)" "install QEMU"
[ "$WALK_SECUREBOOT" != true ] || require_tool swtpm "install swtpm: the VMs need a TPM to keep their Secure Boot state"
require_container_cli
if [ -d "$WALK_DIR" ] || [ -d "$WALK_STATE" ]; then
  die "$WALK_DIR or $WALK_STATE exists: 'just lab walkthrough destroy' first"
fi

# Everything the recipes keep outside the repository goes under the walkthrough's folder,
# so your own Thyra state and signers are left alone.
export XDG_CONFIG_HOME="$WALK_DIR/config" XDG_STATE_HOME="$WALK_DIR/state-home"
# hack/lib.sh exported this checkout's settings: the recipes must read the repository's own.
unset THYRA_DOMAIN TALOS_INSTALLER TALOS_INSTALLER_IMAGE SECUREBOOT SCHEMATIC_ID TALOS_ARCH THYRA_URL_SERIAL
export CONTAINER_CLI LAB_ARCH
mkdir -p "$WALK_DIR" "$XDG_CONFIG_HOME/thyra" "$XDG_STATE_HOME"

step "0. Your cluster repository: a copy of this one, with a signing key, pushed to a git server"
mkdir -p "$repo" "$WALK_DIR/git"
tar --exclude=./build --exclude=./.secrets --exclude=./.git -cf - . | tar -xf - -C "$repo"
ssh-keygen -q -t ed25519 -N "" -C walkthrough -f "$WALK_DIR/signing-key"
git init -q --bare -b main "$WALK_DIR/git/cluster.git"
(
  cd "$repo"
  git init -q -b main
  git config user.name "Walkthrough" && git config user.email walkthrough@example.com
  git config gpg.format ssh && git config user.signingkey "$WALK_DIR/signing-key.pub"
  # Whatever signs your own commits (an agent, a password manager), these use this key.
  git config gpg.ssh.program ssh-keygen
  git config commit.gpgsign true
  git remote add origin "$WALK_DIR/git/cluster.git"
)
git daemon --reuseaddr --base-path="$WALK_DIR/git" --export-all --listen=0.0.0.0 \
  --detach --pid-file="$WALK_DIR/git-daemon.pid" "$WALK_DIR/git"
thyra_repo="git://$host_ip/cluster.git"
note "the repository Thyra follows: $thyra_repo"

step "1. edit talos/cluster.yaml, then just talos schematic"
# One extension and one kernel argument, so the walkthrough sees that boot media and the
# installer carry what the schematic asks for. VMs have no serial number, and Talos would
# wait 90 seconds for one before each ask: enrolment.serial false leaves it out.
cluster="$repo/talos/cluster.yaml"
yq -i '.spec.talos.arch = strenv(LAB_ARCH) | .spec.enrolment.serial = false |
  .spec.talos.schematic.customization = {"extraKernelArgs": ["thyra.walkthrough=1"],
    "systemExtensions": {"officialExtensions": ["siderolabs/util-linux-tools"]}}' "$cluster"
sed -n '/^spec:/,$p' "$cluster" | sed 's/^/   /'
run talos schematic

if [ "$WALK_SECUREBOOT" = true ]; then
  step "Secure Boot (docs/secure-boot.md): just talos keys, then secureBoot and installer in talos/cluster.yaml"
  run talos keys
  installer="$LAB_GATEWAY:$registry_port/talos/installer"
  INSTALLER=$installer yq -i '.spec.talos.secureBoot = true | .spec.talos.installer = strenv(INSTALLER)' "$cluster"
  # The registry here speaks plain HTTP, so the machines are told so.
  cat > "$repo/talos/common/registry.yaml" <<EOF
# The installer comes from a registry of our own that speaks plain HTTP.
apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: $LAB_GATEWAY:$registry_port
endpoints:
  - url: http://$LAB_GATEWAY:$registry_port
EOF
  note "a registry on this machine, as the place the machines pull the installer from"
  nohup crane registry serve --address "0.0.0.0:$registry_port" > "$WALK_DIR/registry.log" 2>&1 &
  echo $! > "$WALK_DIR/registry.pid"
  wait_for "the registry answers" 30 curl -fs "http://127.0.0.1:$registry_port/v2/"
  # The bridge the machines will reach it on doesn't exist yet: push through localhost.
  TALOS_REGISTRY="127.0.0.1:$registry_port/talos/installer" run talos installer
fi

# What a user edits for their hardware: the install disk (the VMs' OS disk is virtio).
perl -pi -e 's|match: .*|match: disk.transport == "virtio"|' "$repo/talos/common/install.yaml"

step "2. just cluster init"
run cluster init

step "3. just thyra init, and 4. edit .secrets/thyra.env"
run thyra init
perl -pi -e "s|^THYRA_DOMAIN=.*|THYRA_DOMAIN=$LAB_GATEWAY|; s|^THYRA_REPO=.*|THYRA_REPO=$thyra_repo|; s|^THYRA_TLS=.*|THYRA_TLS=files|" \
  "$repo/.secrets/thyra.env"
note "THYRA_DOMAIN=$LAB_GATEWAY, THYRA_REPO=$thyra_repo, THYRA_TLS=files"

step "5. just thyra ca"
run thyra ca "$LAB_GATEWAY" 127.0.0.1 localhost

step "6. just thyra password"
password=$(openssl rand -hex 12)
printf '%s\n%s\n' "$password" "$password" | run thyra password

step "7. allowed_signers: the key Thyra trusts"
echo "walkthrough@example.com namespaces=\"git\" $(cat "$WALK_DIR/signing-key.pub")" > "$XDG_CONFIG_HOME/thyra/allowed_signers"

commit "walkthrough: schematic, install disk and Secure Boot settings"

step "8. just thyra image, and 9. just thyra local"
run thyra image
(cd "$repo" && nohup just thyra local > "$WALK_DIR/thyra.log" 2>&1 &)
ca="$repo/.secrets/thyra-ca/ca.crt"
wait_for "Thyra answers on https://127.0.0.1:8443" 120 curl -fs --cacert "$ca" https://127.0.0.1:8443/healthz

step "10. just node iso node-1"
run node iso node-1
iso="$repo/build/iso/node-1-$TALOS_VERSION.iso"
token_hash=$(cd "$repo" && just node token node-1 | sed -n 's/^tokenSha256 for node-1: //p')

step "11 and 12. Power on $WALK_NODES machines with the ISO as their boot medium"
note "here: VMs with UEFI firmware in setup mode$([ "$WALK_SECUREBOOT" != true ] || echo ' and a TPM'). They all boot node-1's ISO, so they share its token."
tpm=()
[ "$WALK_SECUREBOOT" != true ] || tpm=(--with-tpm2)
mkdir -p "$WALK_DIR/talosctl"
(cd "$WALK_DIR/talosctl" && lab_sudo talosctl cluster create dev --name "$WALK_NAME" --state "$WALK_STATE" \
  --arch "$LAB_ARCH" --talos-version "$TALOS_VERSION" \
  --cidr "$LAB_CIDR" --controlplanes "$WALK_NODES" --workers 0 \
  --memory "$LAB_MEMORY" --cpus "$LAB_CPUS" \
  --iso-path "$iso" --skip-injecting-config --wait=false "${tpm[@]}" \
  --disk-driver virtio --disk 10240)

step "13. just thyra machines"
pending() { [ "$(cd "$repo" && just thyra cli machines --output json | jq '[.machines[] | select(.state == "pending")] | length')" -ge "$WALK_NODES" ]; }
wait_for "$WALK_NODES machines show as pending" 900 pending
run thyra machines

step "14. add talos/machines/<name>.yaml, 15. edit talos/cluster.yaml, 16. git commit -S && git push"
machines=$(cd "$repo" && just thyra cli machines --output json | jq -c '[.machines[] | select(.state == "pending")] | sort_by(.remoteAddr | split(".") | map(tonumber))')
mkdir -p "$repo/talos/machines"
for i in $(seq 0 $(($(jq length <<< "$machines") - 1))); do
  jq -r --arg hash "$token_hash" --argjson i "$i" '.[$i] |
    "apiVersion: thyroros.dev/v1alpha1", "kind: Machine", "metadata:", "  name: node-\($i + 1)", "spec:",
    "  role: controlplane", "  uuid: \(.uuid)", "  address: \(.remoteAddr)", "  tokenSha256: \($hash)"' \
    <<< "$machines" > "$repo/talos/machines/node-$((i + 1)).yaml"
  sed 's/^/   /' "$repo/talos/machines/node-$((i + 1)).yaml"
done
first=$(jq -r '.[0].remoteAddr' <<< "$machines")
mapfile -t addrs < <(jq -r '.[].remoteAddr' <<< "$machines")
# The address Thyra saw a machine from is the machine's own only when nothing sits in
# between: 'just thyra local' runs on the host's network on Linux for that reason.
for a in "${addrs[@]}"; do
  [[ "$a" == "${LAB_GATEWAY%.*}."* ]] ||
    die "Thyra saw a machine from $a, which is not on the lab network ${LAB_CIDR}: take the addresses from the machines' consoles instead"
done
ENDPOINT="https://$first:6443" yq -i '.metadata.name = "walkthrough" | .spec.endpoint = strenv(ENDPOINT)' "$cluster"
commit "walkthrough: enrol $WALK_NODES machines"
run thyra plan

step "17. just thyra unlock"
run thyra unlock
run cluster talosconfig
export TALOSCONFIG="$repo/.secrets/talosconfig"
for a in "${addrs[@]}"; do
  wait_for "$a fetched its config, installed and answers on the Talos API" 1200 talosctl -n "$a" -e "$a" version --short
done

step "18. just cluster bootstrap"
run cluster bootstrap
note "waiting for the cluster to be healthy"
talosctl -n "$first" -e "$first" health --wait-timeout 20m \
  --control-plane-nodes "$(IFS=,; echo "${addrs[*]}")" --worker-nodes "" > "$WALK_DIR/health.log" 2>&1 ||
  { tail -n 30 "$WALK_DIR/health.log"; die "the cluster did not become healthy"; }
run cluster kubeconfig
export KUBECONFIG="$repo/.secrets/kubeconfig"
kubectl get nodes -o wide | sed 's/^/   /'

step "Check: what the machines booted"
for a in "${addrs[@]}"; do
  sb=$(talosctl -n "$a" -e "$a" get securitystate -o json | jq -r '.spec.secureBoot')
  cmdline=$(talosctl -n "$a" -e "$a" read /proc/cmdline)
  ext=$(talosctl -n "$a" -e "$a" get extensions -o json | jq -rs '[.[].spec.metadata.name] | join(",")')
  note "$a: secureBoot=$sb extensions=$ext"
  [ "$WALK_SECUREBOOT" != true ] || [ "$sb" = true ] || die "$a runs without Secure Boot"
  [[ "$cmdline" == *thyra.walkthrough=1* ]] || die "$a lacks the schematic's kernel argument: $cmdline"
  [[ ",$ext," == *,util-linux-tools,* ]] || die "$a lacks the schematic's extension: $ext"
done

step "20. just thyra sync: a later change"
cat > "$repo/talos/common/sysctl.yaml" <<'EOF'
apiVersion: v1alpha1
kind: SysctlConfig
params:
  net.ipv4.tcp_keepalive_time: "601"
EOF
commit "walkthrough: a sysctl"
run thyra plan
run thyra sync
for a in "${addrs[@]}"; do
  v=$(talosctl -n "$a" -e "$a" read /proc/sys/net/ipv4/tcp_keepalive_time)
  [ "$v" = 601 ] || die "$a has tcp_keepalive_time=$v, not 601"
done
note "every node has the new value"

if [ "$WALK_SECUREBOOT" = true ] && [ "$WALK_UPGRADE" = true ]; then
  step "An upgrade with Secure Boot: a second signed installer (docs/secure-boot.md, Upgrades)"
  installer2="$LAB_GATEWAY:$registry_port/talos/installer-2"
  INSTALLER=$installer2 yq -i '.spec.talos.schematic.customization.extraKernelArgs += ["thyra.walkthrough=upgraded"] |
    .spec.talos.installer = strenv(INSTALLER)' "$cluster"
  TALOS_REGISTRY="127.0.0.1:$registry_port/talos/installer-2" run talos installer
  commit "walkthrough: upgrade to the second installer"
  run thyra plan
  run thyra sync
  for a in "${addrs[@]}"; do
    sb=$(talosctl -n "$a" -e "$a" get securitystate -o json | jq -r '.spec.secureBoot')
    cmdline=$(talosctl -n "$a" -e "$a" read /proc/cmdline)
    [ "$sb" = true ] || die "$a lost Secure Boot in the upgrade"
    [[ "$cmdline" == *thyra.walkthrough=upgraded* ]] || die "$a did not boot the second installer: $cmdline"
    note "$a: upgraded, secureBoot=$sb"
  done
fi

step "Done"
run thyra cli status
note "The cluster is up. 'just lab walkthrough destroy' removes it."
