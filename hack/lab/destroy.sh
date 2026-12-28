#!/usr/bin/env bash
# just lab destroy: remove the VMs and the lab's cluster.
source hack/lab/lib.sh
lab_remote lab destroy "$@"
lab_address remove 2> /dev/null || true # if it stopped before the VMs started
if [ -d "$LAB_DIR/state/$LAB_NAME" ]; then
  lab_talosctl_cluster destroy
fi
# talosctl made state/ as root.
[ ! -d "$LAB_DIR" ] || lab_sudo rm -rf "$LAB_DIR"
echo "The lab is gone."
