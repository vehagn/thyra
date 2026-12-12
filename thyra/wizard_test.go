package main

import (
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/workspace"
)

func TestZotAddress(t *testing.T) {
	w := &workspace.Workspace{Context: &v1alpha1.Context{}}

	if got := zotAddress(w, &bootstrapOptions{}); got != "" {
		t.Errorf("no cache: %q", got)
	}

	if got := zotAddress(w, &bootstrapOptions{zot: "nas.example.com"}); got != "nas.example.com:5000" {
		t.Errorf("--zot host: %q", got)
	}

	w.Context.Spec.Zot = &v1alpha1.ZotSpec{Address: "10.0.0.2:5443"}

	if got := zotAddress(w, &bootstrapOptions{}); got != "10.0.0.2:5443" {
		t.Errorf("the workspace's: %q", got)
	}

	if !inZot(w, "10.0.0.2:5443/talos/installer") || inZot(w, "ghcr.io/you/talos-installer") {
		t.Error("inZot")
	}

	if registryOptions(w, "ghcr.io/you/talos-installer") != nil {
		t.Error("another registry keeps docker's logins")
	}
}
