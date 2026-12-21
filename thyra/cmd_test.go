package main

import "testing"

func TestCapitalise(t *testing.T) {
	for in, want := range map[string]string{
		"no cluster.yaml here":                  "No cluster.yaml here",
		"/home/runner/cluster: no cluster.yaml": "/home/runner/cluster: no cluster.yaml",
		"RSA keys only":                         "RSA keys only",
		"  bootstrap: failed":                   "  Bootstrap: failed",
		"":                                      "",
		"Already":                               "Already",
		"is this the folder?.":                  "Is this the folder?",
		"done it..":                             "Done it.",
	} {
		if got := capitalise(in); got != want {
			t.Errorf("capitalise(%q) = %q, want %q", in, got, want)
		}
	}
}
