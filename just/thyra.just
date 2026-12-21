import "common.just"

set working-directory := ".."

[private]
default:
    @just --list thyra --unsorted

# Build the thyra CLI from this checkout and install it (go install: into $(go env GOBIN), else $(go env GOPATH)/bin)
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
