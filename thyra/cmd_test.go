package main

import (
	"errors"
	"io"
	"testing"

	"github.com/vehagn/thyra/thyra/ui"

	"github.com/spf13/cobra"
)

func TestCapitalise(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"no cluster.yaml here":                  "No cluster.yaml here",
		"/home/runner/cluster: no cluster.yaml": "/home/runner/cluster: no cluster.yaml",
		"RSA keys only":                         "RSA keys only",
		"  bootstrap: failed":                   "  Bootstrap: failed",
		"":                                      "",
		"Already":                               "Already",
		"is this the folder?.":                  "Is this the folder?",
		"done it..":                             "Done it.",
		"there's no machine node-9":             "There's no machine node-9",
		"stopped. Nothing has changed":          "Stopped. Nothing has changed",
		"cluster.yaml has no endpoint":          "cluster.yaml has no endpoint",
	} {
		if got := ui.Capitalise(in); got != want {
			t.Errorf("capitalise(%q) = %q, want %q", in, got, want)
		}
	}
}

// A Ctrl-C or an exit code never reaches fang, whose error path asks the terminal for
// its colours and could wait for a reply the waiting prompt had taken.
func TestQuieten(t *testing.T) {
	t.Parallel()

	for _, want := range []error{ui.ErrInterrupted, exitCode(2)} {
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
