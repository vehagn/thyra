package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/zot"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// dispatch runs a command line, as tests do: plain, the error returned.
func dispatch(args []string) error {
	root := newRoot()
	root.SetArgs(args)

	return root.ExecuteContext(context.Background())
}

// Outside a cluster repository, every command that needs one says the same.
func TestOutsideARepository(t *testing.T) {
	t.Chdir(t.TempDir())
	testkit.CaptureUI(t)

	for _, line := range []string{
		"plan", "sync", "status", "node list", "node remove node-1", "node reset node-1", "node add node-1", "node address node-1",
		"render node-1", "kubeconfig", "talosconfig", "backup", "zot status", "os installer", "os extensions list",
	} {
		if err := dispatch(strings.Fields(line)); err == nil || !strings.HasPrefix(err.Error(), "this isn't a cluster repository") {
			t.Errorf("thyra %s: %v", line, err)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	for line, want := range map[string]string{
		"sycn":           "Did you mean thyra sync?",
		"node lits":      "Did you mean thyra node list?",
		"zot frobnicate": "You can list them all with thyra zot --help",
	} {
		if err := dispatch(strings.Fields(line)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("thyra %s: %v, want %q", line, err, want)
		}
	}
}

// thyra os was thyra talos until Thyra 0.4, which scripts and Jobs in a cluster may still run.
func TestOldNameOfOSCommands(t *testing.T) {
	for _, args := range [][]string{{"talos"}, {"talos", "installer"}, {"talos", "extensions", "add"}} {
		c, _, err := newRoot().Find(args)
		if want := "thyra os" + strings.TrimPrefix(strings.Join(args, " "), "talos"); err != nil || c.CommandPath() != want {
			t.Errorf("%v: %s, want %s: %v", args, c.CommandPath(), want, err)
		}
	}
}

// A folder for zot on another host is never set up for this computer's address, and git leaves its
// logins and key alone.
func TestZotBundle(t *testing.T) {
	testkit.CaptureUI(t)
	t.Chdir(t.TempDir())

	if err := dispatch(strings.Fields("init --yes --name home --distribution talos --zot here")); err != nil {
		t.Fatal(err)
	}

	if err := dispatch(strings.Fields("zot bundle nas")); err == nil || !strings.Contains(err.Error(), "we need the address") {
		t.Fatalf("for this computer's address: %v", err)
	}

	if err := dispatch(strings.Fields("zot bundle nas --address nas.example.com")); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join("nas", zot.KeyFile)); err != nil {
		t.Fatal(err)
	}

	if out, _ := exec.Command("git", "status", "--short").Output(); strings.Contains(string(out), "nas/") {
		t.Errorf("git would commit it:\n%s", out)
	}
}

// A Ctrl-C or an exit code never reaches fang, whose error path asks the terminal for
// its colours and could wait for a reply the waiting prompt had taken.
func TestQuieten(t *testing.T) {
	t.Parallel()

	for _, want := range []error{ui.ErrInterrupted, cli.ExitCode(2)} {
		root := &cobra.Command{Use: "thyra"}
		root.AddCommand(&cobra.Command{Use: "init", RunE: func(*cobra.Command, []string) error { return want }})
		root.SetArgs([]string{"init"})
		root.SetErr(io.Discard)

		var quiet error

		quieten(root, &quiet)

		if err := root.Execute(); err != nil {
			t.Fatalf("%v reached cobra's caller: %v", want, err)
		}

		if !errors.Is(quiet, want) {
			t.Fatalf("quiet = %v, want %v", quiet, want)
		}
	}
}
