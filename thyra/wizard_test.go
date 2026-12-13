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

func TestWizardChecks(t *testing.T) {
	for _, c := range []struct {
		check func(string) error
		in    string
		ok    bool
	}{
		{checkThyraURL, "https://192.0.2.2:8443", true},
		{checkThyraURL, "192.0.2.2:8443", false},
		{checkThyraURL, "http://thyra.example.com", false},
		{checkClusterName, "home", true},
		{checkClusterName, "Home Lab", false},
		{checkZotAddress, "here", true},
		{checkZotAddress, "nas.example.com:5000", true},
		{checkZotAddress, "nas.example.com:port", false},
		{checkRepository, "ghcr.io/you/talos-installer", true},
		{checkRepository, "192.0.2.2:5000/talos/installer", true},
		{checkRepository, "ghcr.io/you/talos-installer:v1.14.7", false},
		{checkRepository, "https://ghcr.io/you/talos-installer", false},
		{checkRepository, "Talos Installer", false},
		{checkPassword, "short", false},
		{checkPassword, "long enough password", true},
	} {
		if err := c.check(c.in); (err == nil) != c.ok {
			t.Errorf("%q: %v", c.in, err)
		}
	}

	if _, err := parseNodes("3"); err != nil {
		t.Error(err)
	}

	if _, err := parseNodes("a,a"); err == nil {
		t.Error("a name twice")
	}
}

func TestNewControlPlanes(t *testing.T) {
	for _, c := range []struct{ have, machines, adding, want, out int }{
		{0, 0, 1, 0, 1}, // one machine: a control plane
		{0, 0, 2, 0, 1}, // two: one control plane and a worker, never two
		{0, 0, 3, 0, 3}, // three: all control planes
		{0, 0, 5, 0, 3}, // five: three, and two workers
		{1, 1, 1, 0, 0}, // a second machine: a worker
		{1, 2, 1, 0, 0}, // a third, after one and a worker: a third would make two control planes
		{1, 2, 2, 0, 2}, // two more: then three
		{3, 3, 2, 0, 0}, // three already
		{0, 0, 2, 2, 2}, // --controlplanes 2 is yours to ask for
	} {
		if got := newControlPlanes(c.have, c.machines, c.adding, c.want); got != c.out {
			t.Errorf("%+v: %d", c, got)
		}
	}

	if checkEmail("you@example.com") != nil || checkEmail("you") == nil {
		t.Error("checkEmail")
	}
}
