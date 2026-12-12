// Package e2e drives Thyra end to end against the VM lab that `just lab up` makes: real
// Talos machines that boot an ISO pointing at Thyra, as bare-metal nodes do. It talks to Thyra
// only through its CLI and HTTP API, and to the machines through talosctl.
//
// The tests need the e2e build tag and a running lab, so plain `go test ./...` skips them.
// Run them with `just lab e2e [scenario]`, which loads the lab's settings into the
// environment. Each step logs what it asks and what it sees.
package e2e
