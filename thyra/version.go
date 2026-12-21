package main

import (
	"runtime/debug"
	"strings"
)

// build says which build of Thyra this is, for thyra version: the commit Go stamped it
// with and that commit's date, and whether the checkout had changes. A build outside a
// git checkout (go install of a module version) has neither, and says nothing.
func build() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}

	var commit, date string

	var modified bool

	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			commit = s.Value
		case "vcs.time":
			date, _, _ = strings.Cut(s.Value, "T")
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}

	if commit == "" {
		return ""
	}

	parts := []string{"commit " + commit[:min(12, len(commit))]}
	if date != "" {
		parts = append(parts, date)
	}

	if modified {
		parts = append(parts, "with local changes")
	}

	return strings.Join(parts, ", ")
}
