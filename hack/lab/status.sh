#!/usr/bin/env bash
# just lab status: the VMs, and the cluster on them.
source hack/lab/lib.sh
lab_remote lab status "$@"
lab_talosctl_cluster show
lab_cluster
thyra status
