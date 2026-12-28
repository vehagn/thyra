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
    go generate ./bootmedium # goes on the boot ISOs
    go install -ldflags "-X github.com/vehagn/thyra/thyra/cmd/cli.Version={{thyra_version}}" .
    bin=$(go env GOBIN)
    [ -n "$bin" ] || bin=$(go env GOPATH)/bin
    echo "Installed $bin/thyra: $("$bin/thyra" version)"
    case ":$PATH:" in
      *":$bin:"*) ;;
      *) echo "$bin is not on your PATH: add it, e.g. export PATH=\"$bin:\$PATH\" in your shell's profile." ;;
    esac

# Run Thyra's tests
test:
    go -C thyra generate ./bootmedium
    go -C thyra vet ./...
    go -C thyra test ./...

# Look for bugs, deprecated calls, and code that isn't formatted (thyra/.golangci.yml)
lint:
    go -C thyra run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run ./...

# Look for known vulnerabilities in the code that Thyra uses
vulnerabilities:
    go -C thyra run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

# thyra init in a scratch folder, then render and validate what it wrote (Flux included), as CI does
check:
    #!/usr/bin/env bash
    source hack/lib.sh
    dir=$(mktemp -d)
    trap 'rm -rf "$dir"' EXIT
    thyra_cli init "$dir/cluster" --yes --thyra-url https://192.0.2.5:8443 \
      --flux-operator --repo-url https://git.example.com/cluster.git > /dev/null
    bin=$PWD/build/bin/thyra
    cd "$dir/cluster" && "$bin" render --check --throwaway-secrets --all
