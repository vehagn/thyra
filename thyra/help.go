package main

import (
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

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
%[1]s │  ∘ │%[4]s  %[3]sθύρα, door: Talos configs from signed git commits%[4]s
%[1]s │    │%[4]s  %[3]sTalos %[6]s%[4]s
%[1]s └────┘%[4]s

`, door, name, dim, reset, version, defaultTalosVersion())
}

var (
	// "  thyra node iso <name> [--out file]    description"
	commandLine = regexp.MustCompile(`^(  )(thyra(?: [a-z][a-z-]*(?:\|[a-z-]+)*)*)(.*)$`)
	argToken    = regexp.MustCompile(`(<[^>]+>|\[[^\]]+\]|--[a-z][a-z-]*)`)
)

// printUsage writes the usage text, with a banner, and coloured when f is a terminal.
func printUsage(f *os.File) {
	styled := colour(f)

	var b strings.Builder

	b.WriteString(banner(styled))
	b.WriteString(styleUsage(usage, styled))
	io.WriteString(f, b.String())
}

// styleUsage colours section headings, command names and their arguments.
func styleUsage(text string, styled bool) string {
	if !styled {
		return text
	}

	var b strings.Builder

	for line := range strings.Lines(text) {
		body := strings.TrimSuffix(line, "\n")

		switch {
		case body != "" && !strings.HasPrefix(body, " ") && strings.HasSuffix(body, ":"):
			body = styleHeading + body + styleReset
		case commandLine.MatchString(body):
			m := commandLine.FindStringSubmatch(body)
			rest := m[3]

			// The description starts at the first run of two or more spaces.
			args, desc := rest, ""
			if i := strings.Index(rest, "  "); i >= 0 {
				args, desc = rest[:i], rest[i:]
			}

			args = argToken.ReplaceAllString(args, styleArg+"$1"+styleReset)
			body = m[1] + styleCommand + m[2] + styleReset + args + desc
		case strings.HasPrefix(body, "  ") && strings.Contains(body, "--"):
			// an argument line wrapped below its command
			body = argToken.ReplaceAllString(body, styleArg+"$1"+styleReset)
		}

		b.WriteString(body)

		if strings.HasSuffix(line, "\n") {
			b.WriteString("\n")
		}
	}

	return b.String()
}
