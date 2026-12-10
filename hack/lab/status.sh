#!/usr/bin/env bash
# just lab status: the VMs, and the machines Thyra has seen.
source hack/lab/lib.sh
lab_remote lab status "$@"
lab_env
lab_talosctl_cluster show
echo
if kill -0 "$(cat "$LAB_DIR/thyra.pid" 2> /dev/null)" 2> /dev/null; then
  "$THYRA_BIN" machines
else
  echo "Thyra is not running (log: $LAB_DIR/thyra.log)"
fi
