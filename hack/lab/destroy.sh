#!/usr/bin/env bash
# just lab destroy: remove the VMs and the lab's cluster.
source hack/lab/lib.sh
lab_remote lab destroy "$@"
lab_address remove 2> /dev/null || true # if it stopped before the VMs started
for p in "$LAB_DIR"/*.pid; do # the registry, and what mixed.sh starts
  [ ! -f "$p" ] || lab_sudo pkill -F "$p" || true
done
if ip link show "$LAB_TAP" > /dev/null 2>&1; then
  lab_sudo ip link delete "$LAB_TAP"
  lab_arm64_internet -D || true
fi
if [ -d "$LAB_DIR/state/$LAB_NAME" ]; then
  lab_talosctl_cluster destroy
fi
# talosctl made state/ as root.
[ ! -d "$LAB_DIR" ] || lab_sudo rm -rf "$LAB_DIR"
echo "The lab is gone."
