package main

import (
	"fmt"
	"os"

	"golang.org/x/term"
)

// ANSI styles for the help text.
const (
	styleReset   = "\033[0m"
	styleBold    = "\033[1m"
	styleDim     = "\033[2m"
	styleHeading = "\033[1;36m" // bold cyan
	styleCommand = "\033[1;32m" // bold green
	styleArg     = "\033[33m"   // yellow
	styleDoor    = "\033[38;5;173m"
)

// colour reports whether to style output to f: a terminal, NO_COLOR unset
// (https://no-color.org) and TERM not dumb. FORCE_COLOR styles it anyway.
func colour(f *os.File) bool {
	switch {
	case os.Getenv("FORCE_COLOR") != "":
		return true
	case os.Getenv("NO_COLOR") != "", os.Getenv("TERM") == "dumb":
		return false
	default:
		return term.IsTerminal(int(f.Fd()))
	}
}

// banner is a small door, θύρα, beside the name and version.
func banner(styled bool) string {
	door, name, dim, reset := "", "", "", ""
	if styled {
		door, name, dim, reset = styleDoor, styleBold, styleDim, styleReset
	}

	return fmt.Sprintf(`%[1]s ┌────┐%[4]s
%[1]s │    │%[4]s  %[2]sthyra%[4]s %[5]s
%[1]s │   ∘│%[4]s  %[3]sθύρα, door: Talos configs from signed git commits%[4]s
%[1]s │    │%[4]s  %[3]sTalos %[6]s%[4]s
%[1]s └────┘%[4]s

`, door, name, dim, reset, version, defaultTalosVersion())
}
