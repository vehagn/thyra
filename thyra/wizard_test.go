package main

import (
	"bufio"
	"io"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

func TestZotAddress(t *testing.T) {
	t.Parallel()

	w := &workspace.Workspace{Context: &v1alpha1.Context{}}

	if got := zotAddress(w, &bootstrapOptions{}); got != "" {
		t.Errorf("no cache: %q", got)
	}

	if got := zotAddress(w, &bootstrapOptions{zot: "nas.example.com"}); got != "nas.example.com:5443" {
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
	t.Parallel()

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
		{checkNTP, "time.cloudflare.com", true},
		{checkNTP, "ntp.example.com, 192.0.2.1,2001:db8::1", true},
		{checkNTP, " , ", false},
		{checkNTP, "ntp example com", false},
		{checkDiskSelector, `disk.transport == "nvme"`, true},
		{checkDiskSelector, `disk.transport == "nvme" && disk.size < 300u * GB`, true},
		{checkDiskSelector, `!disk.rotational && disk.model.contains("Samsung")`, true},
		{checkDiskSelector, "disk.size >", false},
		{checkDiskSelector, "disk.colour == 1", false},
		{checkDiskSelector, "", false},
		{checkVersion, "v1.15.0", true},
		{checkVersion, "1.35.0", true},
		{checkVersion, "v1.15.0-heimdall.3", true},
		{checkVersion, "latest", false},
		{checkTalosVersion, "v1.14.0", true},
		{checkTalosVersion, "1.15.0-heimdall.3", true},
		{checkTalosVersion, "v1.13.5", false},
		{checkTalosVersion, "v1.15", false},
		{checkPath, "machineconfig", true},
		{checkPath, "clusters/home/talos", true},
		{checkPath, ".", true},
		{checkPath, "../elsewhere", false},
		{checkPath, "/etc", false},
		{checkPath, ".thyra", false},
		{checkPath, "./.git/hooks", false},
		{checkThyraURL, "https://192.0.2.5:8443", true},
		{checkThyraURL, "https://192.0.2.5:8443?a=b", false},
		{checkThyraURL, "http://192.0.2.5:8443", false},
	} {
		if err := c.check(c.in); (err == nil) != c.ok {
			t.Errorf("%q: %v", c.in, err)
		}
	}

}

func TestWithV(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{"1.35.0": "v1.35.0", "v1.35.0": "v1.35.0", " v1.15.0-rc.0 ": "v1.15.0-rc.0"} {
		if got := withV(in); got != want {
			t.Errorf("withV(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCELError(t *testing.T) {
	t.Parallel()

	err := checkDiskSelector("disk.size >")
	if err == nil || strings.Contains(err.Error(), "<input>") || strings.Contains(err.Error(), "expecting") {
		t.Errorf("want the gist of the CEL error: %v", err)
	}
}

// With --advanced the install disk is picked from each machine's own, unless you write a
// selector.
func TestAskInstallDisk(t *testing.T) {
	t.Parallel()

	const small = `disk.transport == "nvme" && disk.size < 300u * GB`

	for answers, want := range map[string]string{
		"\n":                              scaffold.DefaultInstallDisk,
		"pick\n":                          scaffold.DefaultInstallDisk,
		"2\ndisk.colour\n" + small + "\n": small,
	} {
		o := bootstrapOptions{advanced: true, installDisk: scaffold.DefaultInstallDisk,
			set: map[string]bool{"control-plane-workloads": true}}
		p := &ui.Prompter{In: bufio.NewReader(strings.NewReader(answers)), Out: io.Discard, TTY: true}

		a := &asker{p: p, w: &workspace.Workspace{Root: t.TempDir()}, o: &o, c: &modules.Cluster{}}

		if err := a.machines(); err != nil || o.installDisk != want {
			t.Errorf("%q: %s, %v; want %s", answers, o.installDisk, err, want)
		}
	}
}
