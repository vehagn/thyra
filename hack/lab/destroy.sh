#!/usr/bin/env bash
# just lab-destroy: stop Thyra, remove the VMs and the lab's state. Keeps build/lab-cache.
source hack/lab/lib.sh
lab_remote lab-destroy "$@"
if [ -f "$LAB_DIR/thyra.pid" ]; then
  kill "$(cat "$LAB_DIR/thyra.pid")" 2> /dev/null || true
fi
if [ -d "$LAB_DIR/state/$LAB_NAME" ]; then
  lab_talosctl_cluster destroy
fi
# talosctl made state/ as root.
[ -d "$LAB_DIR" ] && lab_sudo rm -rf "$LAB_DIR"
echo "The lab is gone."
