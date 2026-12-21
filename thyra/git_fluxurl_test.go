package main

import "testing"

func TestFluxURL(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:vehagn/homelab.git":      "https://github.com/vehagn/homelab.git",
		"github.com:owner/repo":                  "https://github.com/owner/repo",
		"ssh://git@github.com/owner/repo.git":    "https://github.com/owner/repo.git",
		"ssh://git@git.example.com:2222/a/b.git": "https://git.example.com/a/b.git",
		"https://github.com/owner/repo.git":      "https://github.com/owner/repo.git",
		"http://gitea.lan/owner/repo.git":        "http://gitea.lan/owner/repo.git",
		"/srv/git/repo.git":                      "/srv/git/repo.git",
		"./a:b":                                  "./a:b",
		"":                                       "",
	} {
		if got := fluxURL(in); got != want {
			t.Errorf("fluxURL(%q) = %q, want %q", in, got, want)
		}
	}
}
