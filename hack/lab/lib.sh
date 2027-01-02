# Settings and helpers for the VM lab (hack/lab/*.sh). Sourced after hack/lib.sh.
# Every setting can be overridden from the environment, e.g. LAB_NODES=1 just lab up.
# shellcheck shell=bash
# shellcheck disable=SC2034 # the settings are used by the scripts that source this file

# shellcheck source=hack/lib.sh
source hack/lib.sh

# The lab's cluster, its thyra, and the VMs. `just lab destroy` removes it.
LAB_DIR="$PWD/build/lab"
LAB_NAME=${LAB_NAME:-thyra-lab}
LAB_NODES=${LAB_NODES:-3}
LAB_MEMORY=${LAB_MEMORY:-3GiB}
LAB_CPUS=${LAB_CPUS:-2}
# The VMs get 10.5.0.2 and up; the host is the bridge gateway, and Thyra listens there.
LAB_CIDR=${LAB_CIDR:-10.5.0.0/24}
LAB_GATEWAY=${LAB_GATEWAY:-10.5.0.1}
LAB_THYRA_PORT=${LAB_THYRA_PORT:-18080}
# With a port, we build our own installer, and push it to a registry that runs there.
LAB_REGISTRY_PORT=${LAB_REGISTRY_PORT:-}
# The network card of the machine that mixed.sh emulates, as this machine sees it.
LAB_TAP=thyra-lab-arm

# The VMs run the host's own architecture, so no CPU is emulated: arm64 on an Apple
# silicon Mac (QEMU with hvf), amd64 on x86 Linux (QEMU with KVM).
host_arch() {
  case "$(uname -m)" in
    x86_64 | amd64) echo amd64 ;;
    arm64 | aarch64) echo arm64 ;;
    *) die "unsupported host architecture $(uname -m)" ;;
  esac
}
LAB_ARCH=${LAB_ARCH:-$(host_arch)}

# lab_remote <recipe> [args...]: with LAB_HOST set, run the recipe on that machine over SSH
# instead, after copying this checkout there (secrets and build output stay here). Lets a
# Mac drive the x86 tier on a Linux box. Returns only when not remote.
lab_remote() {
  [ -n "${LAB_HOST:-}" ] && [ -z "${LAB_REMOTE:-}" ] || return 0
  local dir=${LAB_HOST_DIR:-thyra-lab}
  echo "Running 'just $*' on $LAB_HOST:$dir"
  rsync -a --delete --exclude /build/ --exclude /.thyra/ --exclude .git/ ./ "$LAB_HOST:$dir/"
  # shellcheck disable=SC2029 # expanded here on purpose
  ssh -t "$LAB_HOST" "cd $dir && LAB_REMOTE=1 just $(printf '%q ' "$@")"
  exit
}

# sudo for talosctl cluster: it makes bridges and tap devices (Linux) or vmnet (macOS).
# Keeps HOME so talosctl finds its caches, and PATH so sudo finds the same tools.
lab_sudo() { sudo --preserve-env=HOME,PATH "$@"; }

# lab_address add|remove: LAB_GATEWAY on this machine's loopback. thyra bootstrap checks that Thyra
# answers there before it builds the ISO, and the bridge that has it later comes with the VMs, which
# need the ISO. Remove it again before they start.
lab_address() {
  if [ "$(uname -s)" = Darwin ]; then
    if [ "$1" = add ]; then sudo ifconfig lo0 alias "$LAB_GATEWAY/32"; else sudo ifconfig lo0 -alias "$LAB_GATEWAY"; fi
  elif [ "$1" = add ]; then
    lab_sudo ip address replace "$LAB_GATEWAY/32" dev lo
  else
    lab_sudo ip address delete "$LAB_GATEWAY/32" dev lo
  fi
}

# lab_rollout <repository>: a changed machine has to be ready for 5 seconds before the next one, not 30.
lab_rollout() {
  cat > "$1/machineconfig/rollout.yaml" <<YAML
apiVersion: thyroros.dev/v1alpha1
kind: RolloutPolicy
metadata:
  name: rollout
spec:
  readyFor: 5s
YAML
}

lab_talosctl_cluster() {
  lab_sudo talosctl cluster "$@" --name "$LAB_NAME" --state "$LAB_DIR/state"
}

# lab_arm64_internet -I|-D: add or remove what lets the arm64 machine reach the internet. talosctl does that for
# its own VMs, one address at a time.
lab_arm64_internet() {
  local ip=${LAB_GATEWAY%.*}.64
  lab_sudo iptables -w -t nat "$1" POSTROUTING -s "$ip" ! -d "$LAB_CIDR" -j MASQUERADE
  lab_sudo iptables -w "$1" FORWARD -s "$ip" -j ACCEPT
  lab_sudo iptables -w "$1" FORWARD -d "$ip" -j ACCEPT
}

# lab_arm64 <bridge> <iso>: an emulated arm64 machine on a bridge, which starts from its disk, or else from a
# USB stick with the ISO. The lab's own DHCP server only answers the VMs it knows, so dnsmasq gives this one its address.
lab_arm64() {
  local bridge=$1 iso=$2 mac=52:54:00:00:64:01 firmware=/usr/share/AAVMF
  lab_sudo dnsmasq --conf-file=/dev/null --port=0 --interface="$bridge" --bind-dynamic --leasefile-ro \
    --dhcp-range="${LAB_GATEWAY%.*}.64,static" --dhcp-host="$mac,${LAB_GATEWAY%.*}.64,infinite" --dhcp-ignore=tag:!known \
    --dhcp-option=option:router,"$LAB_GATEWAY" --dhcp-option=option:dns-server,"${LAB_DNS:-1.1.1.1,8.8.8.8}" \
    --pid-file="$LAB_DIR/dnsmasq.pid" --log-dhcp --log-facility="$LAB_DIR/dnsmasq.log"
  lab_sudo ip tuntap add "$LAB_TAP" mode tap
  lab_sudo ip link set "$LAB_TAP" master "$bridge" up
  lab_arm64_internet -I
  truncate -s 10G "$LAB_DIR/arm64.disk"
  cp "$firmware/AAVMF_VARS.fd" "$LAB_DIR/arm64-vars.fd"
  lab_sudo qemu-system-aarch64 -daemonize -pidfile "$LAB_DIR/arm64.pid" -display none -serial "file:$LAB_DIR/arm64.log" \
    -machine virt,gic-version=3 -accel tcg,thread=multi -cpu cortex-a76 -smp 4 -m 3G \
    -drive "if=pflash,format=raw,readonly=on,file=$firmware/AAVMF_CODE.fd" \
    -drive "if=pflash,format=raw,file=$LAB_DIR/arm64-vars.fd" \
    -drive "if=none,id=disk,format=raw,cache=unsafe,file=$LAB_DIR/arm64.disk" -device virtio-blk-pci,drive=disk,bootindex=1 \
    -drive "if=none,id=iso,format=raw,readonly=on,file=$iso" -device qemu-xhci -device usb-storage,drive=iso,bootindex=2 \
    -netdev "tap,id=net,ifname=$LAB_TAP,script=no,downscript=no" -device "virtio-net-pci,netdev=net,mac=$mac,romfile=" \
    -device virtio-rng-pci -uuid 7468797a-0000-4000-8000-000000000064
}

# lab_cluster: go to the lab's cluster repository, with its thyra and its access.
lab_cluster() {
  [ -f "$LAB_DIR/cluster/.thyra/talosconfig" ] || die "there's no cluster in the lab: run 'just lab up'"
  cd "$LAB_DIR/cluster"
  export PATH="$LAB_DIR:$PATH" TALOSCONFIG="$PWD/.thyra/talosconfig" KUBECONFIG="$PWD/.thyra/kubeconfig"
  LAB_NODES=$(find machineconfig/machines -name 'node-*.yaml' | wc -l)
}
