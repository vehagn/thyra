#!/usr/bin/env bash
# just lab status: the VMs, and the cluster on them.
source hack/lab/lib.sh
lab_remote lab status "$@"
# show looks for a cluster in Docker unless it's told otherwise.
lab_talosctl_cluster show --provisioner qemu
lab_cluster
thyra status
