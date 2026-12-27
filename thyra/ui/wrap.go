package ui

import (
	"strings"
	"unicode/utf8"
)

// Hang wraps text that starts at a column, and keeps it there.
func Hang(text string, at, width int) string {
	if width-at < 20 {
		return text
	}

	return strings.ReplaceAll(wrap(text, width-at), "\n", "\n"+strings.Repeat(" ", at))
}

// wrap breaks lines that are wider than width between words, and indents the rest of each as far
// as its text: past the mark of a list or a tick. The terminal would break them anywhere.
func wrap(s string, width int) string {
	var out []string

	for l := range strings.SplitSeq(s, "\n") {
		plain := []rune(Plain(l))
		if len(plain) <= width {
			out = append(out, l)

			continue
		}

		indent := len(plain) - len([]rune(strings.TrimLeft(string(plain), " ✓✗!·…?")))
		if indent > width/2 {
			indent = 0
		}

		var b strings.Builder

		at := 0

		for i, word := range strings.Split(l, " ") {
			n := utf8.RuneCountInString(Plain(word))

			switch {
			case i == 0:
			case at > indent && at+1+n > width:
				b.WriteString("\n" + strings.Repeat(" ", indent))
				at = indent
			default:
				b.WriteByte(' ')
				at++
			}

			b.WriteString(word)
			at += n
		}

		out = append(out, b.String())
	}

	return strings.Join(out, "\n")
}
