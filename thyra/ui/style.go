package ui

import (
	"os"
	"regexp"

	"golang.org/x/term"
)

// The styles, as ANSI codes: what they're for, and otherwise their colours.
const (
	Reset   = "\033[0m"
	Bold    = "\033[1m"
	Dim     = "\033[2m"
	Heading = "\033[1;36m" // bold cyan
	Command = "\033[1;32m" // bold green
	Door    = "\033[38;5;173m"
	folder  = "\033[1;34m" // bold blue

	Green   = "\033[32m"
	Yellow  = "\033[33m"
	Red     = "\033[31m"
	Cyan    = "\033[36m"
	Magenta = "\033[35m"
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

var codes = regexp.MustCompile(`\033\[[0-9;]*m`)

// Plain is s without its styles.
func Plain(s string) string { return codes.ReplaceAllString(s, "") }
