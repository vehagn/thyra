#!/usr/bin/env bash
# just lab mixed: an arm64 machine in an amd64 cluster, with an installer of our own for both. The arm64
# machine is emulated, which is slow: it takes a quarter of an hour or so to join.
#
# Needs Linux on amd64, and what `just lab up` needs, with crane, kubectl, dnsmasq, iptables, QEMU for arm64
# and its UEFI firmware (qemu-system-arm and qemu-efi-aarch64 on Debian and Ubuntu).
export LAB_NODES=1 LAB_REGISTRY_PORT=${LAB_REGISTRY_PORT:-5001}
source hack/lab/lib.sh
lab_remote lab mixed "$@"
[ "$LAB_ARCH" = amd64 ] || die "the lab's own machine has to be amd64"
require_tool qemu-system-aarch64 "install QEMU for arm64"
for t in crane kubectl dnsmasq iptables jq; do require_tool "$t" "see hack/lab/mixed.sh"; done

hack/lab/up.sh
bridge=$(lab_sudo cat "$LAB_DIR/state/$LAB_NAME/state.yaml" | yq .bridgename)
lab_cluster

step() { printf '\n== %s\n' "$*"; }
address() { yq .spec.address "machineconfig/machines/$1.yaml"; }
# arches: what the installer in the registry is for.
arches() {
  local ref
  ref=$(talosctl -n "$(address node-1)" get machineconfig v1alpha1 -o yaml | yq .spec | yq 'select(.kind == "UnattendedInstallConfig") | .installer.image')
  crane --insecure manifest "$ref" | jq -r '[.manifests[]?.platform.architecture] | sort | join(" ")'
}

step "node-2 is arm64: thyra node add node-2 --arch arm64"
log="$LAB_DIR/add.log"
thyra node add node-2 --arch arm64 --controlplane-nodes 1 --yes --timeout 30m > "$log" 2>&1 &
add=$!
trap 'kill "$add" 2> /dev/null || true' EXIT
until grep -q "== Boot 1 machine" "$log"; do
  kill -0 "$add" 2> /dev/null || { cat "$log"; die "thyra node add stopped early"; }
  sleep 2
done
lab_arm64 "$bridge" "$PWD/.thyra/iso/node-2-$TALOS_VERSION.iso"
tail -n +1 -f "$log" &
tail=$!
rc=0
wait "$add" || rc=$?
sleep 1
kill "$tail"
[ "$rc" = 0 ] || die "thyra node add failed (the machine's screen: $LAB_DIR/arm64.log)"

step "Each machine has its own architecture, and both install from the same image"
[ "$(yq .spec.arch machineconfig/machines/node-2.yaml)" = arm64 ] || die "node-2's Machine doesn't say arm64"
[ "$(yq .spec.arch machineconfig/machines/node-1.yaml)" = null ] || die "node-1's Machine says what cluster.yaml does"
kubectl get nodes -L kubernetes.io/arch
for n in node-1=amd64 node-2=arm64; do
  [ "$(kubectl get node "${n%=*}" -o jsonpath='{.status.nodeInfo.architecture}')" = "${n#*=}" ] || die "${n%=*} isn't ${n#*=}"
done
[ "$(arches)" = "amd64 arm64" ] || die "the installer is for: $(arches)"
thyra plan --detailed-exitcode || die "there's something to sync"

step "A new installer for both, which the machines upgrade to, one at a time"
yq -i '.spec.os.schematic.customization.extraKernelArgs = ["thyra.lab=mixed"]' cluster.yaml
git add -A && git commit -qm "feat: another kernel argument"
thyra os installer --missing
thyra sync --yes
for n in node-1 node-2; do
  [[ "$(talosctl -n "$(address "$n")" read /proc/cmdline)" == *thyra.lab=mixed* ]] || die "$n: the kernel argument isn't there"
done
[ "$(arches)" = "amd64 arm64" ] || die "the new installer is for: $(arches)"

printf '\nAll is well. Run just lab destroy to remove it.\n'
