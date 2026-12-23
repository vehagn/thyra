#!/usr/bin/env bash
# just lab e2e: a quick round on the lab's cluster: a new setting, another schematic, and a reset.
# `just lab walkthrough` tries much more, but only on Linux and amd64.
source hack/lab/lib.sh
lab_remote lab e2e "$@"
lab_cluster

step() { printf '\n== %s\n' "$*"; }
address() { yq .spec.address "machineconfig/machines/$1.yaml"; }
# each <file> <text>: every machine has text in file.
each() {
  local n
  for n in $(seq -f 'node-%g' "$LAB_NODES"); do
    [[ "$(talosctl -n "$(address "$n")" read "$1")" == *"$2"* ]] || die "$n: no '$2' in $1"
  done
}
commit() { git add -A && git commit -qm "$1"; }

now=$(date +%s)

step "A setting is applied once it's committed"
cat > machineconfig/common/lab.yaml <<YAML
apiVersion: v1alpha1
kind: SysctlConfig
params:
  net.ipv4.tcp_keepalive_time: "$((now % 10000 + 100))"
YAML
thyra plan --detailed-exitcode || die "a change that isn't committed is in the plan"
commit "feat: keep connections alive for longer"
thyra sync --yes
each /proc/sys/net/ipv4/tcp_keepalive_time "$((now % 10000 + 100))"

step "A new schematic reinstalls the machines, one at a time"
ARG="thyra.lab=$now" yq -i '.spec.talos.schematic.customization.extraKernelArgs = [strenv(ARG)]' machineconfig/cluster.yaml
thyra talos schematic --register
commit "feat: another kernel argument"
thyra sync --yes
each /proc/cmdline "thyra.lab=$now"
thyra plan --detailed-exitcode || die "there's still something to sync"

step "A machine that is reset leaves etcd, and waits without a config"
last=node-$LAB_NODES
thyra node reset "$last" --yes --wait --system-labels-to-wipe STATE,EPHEMERAL
talosctl -n "$(address "$last")" -e "$(address "$last")" get disks --insecure
! talosctl -n "$(address node-1)" etcd members | grep "$last" || die "$last is still in etcd"

printf '\nAll is well. %s has no config now, so run just lab destroy, and just lab up for a new round.\n' "$last"
