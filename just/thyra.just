import "common.just"

set working-directory := ".."

# Example values for the chart's required settings, to lint and render it as CI does.
chart_check_values := "domain=thyra.example.com,repo.url=https://github.com/example/cluster"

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

# Build the Thyra container image locally (CI publishes tagged releases to ghcr.io)
image tag="dev":
    @source hack/lib.sh; require_container_cli; {{container_cli}} build -f thyra/Containerfile --build-arg VERSION={{tag}} -t {{thyra_image}}:{{tag}} thyra

# Make the chart's CRDs (charts/thyra/crds) again from the status mirror's Go types (thyra/api/mirror)
crds:
    go -C thyra generate ./api/mirror

# Lint and render the Helm chart (charts/thyra) as CI does before it publishes it
chart:
    helm lint charts/thyra --set {{chart_check_values}}
    helm template thyra charts/thyra --namespace thyra --set {{chart_check_values}} > /dev/null

# thyra init in a scratch folder, then render and validate what it wrote (Flux included), as CI does
check:
    #!/usr/bin/env bash
    source hack/lib.sh
    dir=$(mktemp -d)
    trap 'rm -rf "$dir"' EXIT
    THYRA_WORKSPACE=off thyra_cli init "$dir/cluster" --yes --thyra-url https://192.0.2.5:8443 \
      --flux-operator --repo-url https://git.example.com/cluster.git > /dev/null
    THYRA_WORKSPACE=off thyra_cli render --dir "$dir/cluster/talos" --check --throwaway-secrets --all
