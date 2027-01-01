# Test lab (hack/lab/, see docs/developing.md): Talos VMs that boot like bare-metal nodes, with Thyra on this
# machine. arm64 VMs on an Apple silicon Mac, amd64 on x86 Linux with KVM; no nesting.
# Set LAB_HOST=<ssh host> to run the lab recipes on a Linux machine from here instead.

import "common.just"

set working-directory := ".."

[private]
default:
    @just --list lab --unsorted

# Set up a cluster on LAB_NODES (3) Talos VMs, with thyra init and thyra bootstrap
up:
    hack/lab/up.sh

# Show the lab's VMs, and the cluster on them
status:
    hack/lab/status.sh

# Try a new setting, another schematic, and a reset on the lab's cluster
e2e:
    hack/lab/e2e.sh

# Needs Linux on amd64 with KVM, and QEMU for arm64 (hack/lab/mixed.sh lists it all).
#
# Set up a lab with one machine, and add an emulated arm64 one to it
mixed:
    hack/lab/mixed.sh

# Remove the lab's VMs and cluster
destroy:
    hack/lab/destroy.sh

# Needs Linux with KVM, swtpm, crane, kubectl and a container engine (hack/lab/walkthrough.sh
# lists it all). WALK_SECUREBOOT=false leaves Secure Boot out, WALK_PQC=false the post-quantum Talos API; `destroy` removes it again.
#
# Set up a whole cluster as a new user does (thyra init, thyra bootstrap), Secure Boot on, against VMs
walkthrough *args:
    hack/lab/walkthrough.sh {{args}}

# Needs the same as the walkthrough; `destroy` removes it again.
#
# A cluster that builds its own installers, and upgrades itself when the version changes in git
cluster-builds *args:
    hack/lab/cluster-builds.sh {{args}}
