import "common.just"

set working-directory := ".."

[private]
default:
    @just --list thyra --unsorted

# Build the thyra CLI from this checkout and install it (go install: into $(go env GOBIN), else $(go env GOPATH)/bin), and build build/thyra-linux-amd64 for machines booted into a live Linux
install:
    #!/usr/bin/env bash
    set -euo pipefail
    cd thyra
    go install -ldflags "-X main.version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)" .
    bin=$(go env GOBIN)
    [ -n "$bin" ] || bin=$(go env GOPATH)/bin
    echo "Installed $bin/thyra: $("$bin/thyra" version)"
    case ":$PATH:" in
      *":$bin:"*) ;;
      *) echo "$bin is not on your PATH: add it, e.g. export PATH=\"$bin:\$PATH\" in your shell's profile." ;;
    esac
    cd .. && just thyra linux

# Build a static thyra for Linux into build/thyra-linux-<arch> (amd64 or arm64): copy it to a live USB stick for thyra hardware report
linux arch="amd64":
    #!/usr/bin/env bash
    set -euo pipefail
    mkdir -p build
    out="build/thyra-linux-{{arch}}"
    CGO_ENABLED=0 GOOS=linux GOARCH={{arch}} go build -C thyra -trimpath \
      -ldflags "-s -w -X main.version=$(git describe --tags --always --dirty 2>/dev/null || echo dev)" -o "../$out" .
    echo "Built $out: on the machine, sudo ./thyra-linux-{{arch}} hardware report --name <name>"

# Run Thyra's tests
test:
    go -C thyra vet ./...
    go -C thyra test ./...

# thyra init in a scratch folder, then render and validate what it wrote (Flux included), as CI does
check:
    #!/usr/bin/env bash
    source hack/lib.sh
    dir=$(mktemp -d)
    trap 'rm -rf "$dir"' EXIT
    THYRA_WORKSPACE=off thyra_cli init "$dir/cluster" --yes --thyra-url https://192.0.2.5:8443 \
      --flux-operator --repo-url https://git.example.com/cluster.git > /dev/null
    THYRA_WORKSPACE=off thyra_cli render --dir "$dir/cluster/machineconfig" --check --throwaway-secrets --all
