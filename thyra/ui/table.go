package ui

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// Indented is what write writes, further in, for the terminal.
func Indented(write func(io.Writer)) {
	var b strings.Builder

	write(&b)

	for l := range strings.Lines(b.String()) {
		Stderr.Print("     " + l)
	}
}

// Cell is one of a table's, with its style.
type Cell struct {
	Text, Style string
}

// Table writes rows in columns two spaces apart, styling each cell after padding,
// so that colour does not upset the alignment.
func Table(w io.Writer, t *Terminal, rows [][]Cell) {
	widths := map[int]int{}

	for _, r := range rows {
		for i, c := range r {
			widths[i] = max(widths[i], utf8.RuneCountInString(c.Text))
		}
	}

	for _, r := range rows {
		var b strings.Builder

		at := 0

		for i, c := range r {
			if i == len(r)-1 {
				b.WriteString(t.Style(c.Style, Hang(c.Text, at, t.width())))

				break
			}

			at += widths[i] + 2
			b.WriteString(t.Style(c.Style, c.Text) + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(c.Text)+2))
		}

		fmt.Fprintln(w, strings.TrimRight(b.String(), " "))
	}
}

// Diff colours a unified diff: additions green, removals red, hunks cyan.
func Diff(t *Terminal, diff string) string {
	if !t.Styled {
		return diff
	}

	var b strings.Builder

	for line := range strings.Lines(diff) {
		body, nl := strings.CutSuffix(line, "\n")

		switch {
		case strings.HasPrefix(body, "+++"), strings.HasPrefix(body, "---"):
			body = t.Style(Bold, body)
		case strings.HasPrefix(body, "+"):
			body = t.Style(Green, body)
		case strings.HasPrefix(body, "-"):
			body = t.Style(Red, body)
		case strings.HasPrefix(body, "@@"):
			body = t.Style(Cyan, body)
		}

		b.WriteString(body)

		if nl {
			b.WriteString("\n")
		}
	}

	return b.String()
}
