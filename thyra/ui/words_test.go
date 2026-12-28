package ui

import (
	"testing"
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
		if got := Capitalise(in); got != want {
			t.Errorf("capitalise(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDiskSize(t *testing.T) {
	t.Parallel()

	for n, want := range map[int64]string{242528256: "243 MB", 1_500_000_000: "1.5 GB", 62_625_000_000: "63 GB"} {
		if got := DiskSize(n); got != want {
			t.Errorf("DiskSize(%d) = %s, want %s", n, got, want)
		}
	}
}
