# Test lab (hack/lab/, see README.md): Talos VMs that boot like bare-metal nodes, with Thyra on this
# machine. arm64 VMs on an Apple silicon Mac, amd64 on x86 Linux with KVM; no nesting.
# Set LAB_HOST=<ssh host> to run the lab recipes on a Linux machine from here instead.

import "common.just"

set working-directory := ".."

[private]
default:
    @just --list lab --unsorted

# Start Thyra and LAB_NODES (4) Talos VMs that wait in Thyra as pending machines
up:
    hack/lab/up.sh

# Show the lab's VMs and the machines Thyra has seen
status:
    hack/lab/status.sh

# Run the end-to-end scenarios against the lab: all, or one of token, enrol, bootstrap, sync-signed, gates, upgrade, serve, reset
e2e scenario="":
    hack/lab/e2e.sh {{scenario}}

# Stop Thyra and remove the lab's VMs and state (keeps downloaded ISOs)
destroy:
    hack/lab/destroy.sh

# Needs Linux with KVM, swtpm, crane, ssh-keygen, kubectl and a container engine (hack/lab/walkthrough.sh
# lists it all). WALK_SECUREBOOT=false leaves Secure Boot out, WALK_PQC=false the post-quantum Talos API; `destroy` removes it again.
#
# Set up a whole cluster as a new user does (thyra init, thyra bootstrap), Secure Boot on, against VMs
walkthrough *args:
    hack/lab/walkthrough.sh {{args}}
