// Package ui is what Thyra prints and asks in the terminal, so that every command looks the same.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/term"
)

// For styles output to w when w is standard output on a terminal.
func For(w io.Writer) *Terminal {
	if f, ok := w.(*os.File); ok {
		return newTerminal(f)
	}

	return &Terminal{out: w}
}

// Terminal is what a person sees on standard error during init, bootstrap and the other
// commands that take a while: sections, ticks, warnings, a box of next steps, and a
// spinner for slow steps. Styled follows colour (NO_COLOR, TERM=dumb, FORCE_COLOR); Live
// is a terminal, where a spinner redraws in place. Elsewhere (a CI log, a pipe) every
// line is printed once, plain.
type Terminal struct {
	mu     sync.Mutex
	out    io.Writer
	fd     int
	Styled bool
	Live   bool
	spin   *Spinner
}

// Stderr is where Thyra talks to people. Standard output is for what other programs read.
var Stderr = newTerminal(os.Stderr)

// Capture has everything go to w, plain, until it's called back. It's for tests.
func Capture(w io.Writer) (restore func()) {
	saved := Stderr
	Stderr = &Terminal{out: w, fd: -1}

	return func() { Stderr = saved }
}

func newTerminal(f *os.File) *Terminal {
	return &Terminal{
		out:    f,
		fd:     int(f.Fd()),
		Styled: colour(f),
		Live:   term.IsTerminal(int(f.Fd())) && os.Getenv("TERM") != "dumb",
	}
}

// Style wraps s in an ANSI style when the terminal is styled.
func (t *Terminal) Style(code, s string) string {
	if !t.Styled || s == "" {
		return s
	}

	return code + s + Reset
}

// Print writes text, which ends in a newline, above a running spinner.
func (t *Terminal) Print(text string) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.spin != nil {
		io.WriteString(t.out, "\r\033[K")
	}

	io.WriteString(t.out, text)

	if t.spin != nil {
		t.spin.draw()
	}
}

// Line prints a line, and breaks it between words where the terminal is too narrow.
func (t *Terminal) Line(s string) {
	if width := t.width(); width > 0 {
		s = wrap(s, width)
	}

	t.Print(s + "\n")
}

// width is how many columns the terminal has, or 0 when it isn't one.
func (t *Terminal) width() int {
	if width, _, err := term.GetSize(t.fd); t.Live && err == nil {
		return width
	}

	return 0
}

// Say prints a line for a person to follow.
func Say(format string, a ...any) { Stderr.Line(fmt.Sprintf(format, a...)) }

// Section starts a stage of a longer command.
func Section(format string, a ...any) {
	title := fmt.Sprintf(format, a...)
	if Stderr.Styled {
		Stderr.Line("\n" + Stderr.Style(Heading, "▸ ") + Stderr.Style(Bold, title))

		return
	}

	Stderr.Line("\n== " + title)
}

// OK reports something done.
func OK(format string, a ...any) {
	Stderr.Line("   " + Stderr.Style(Green, "✓") + " " + fmt.Sprintf(format, a...))
}

// Item reports a thing made: its name, and what it is, dimmed.
func Item(name, what string) {
	Stderr.Line("   " + Stderr.Style(Green, "✓") + " " + Stderr.Style(Bold, name) + "  " + Stderr.Style(Dim, what))
}

// Info is a line of context.
func Info(format string, a ...any) {
	Stderr.Line("   " + Stderr.Style(Dim, "·") + " " + fmt.Sprintf(format, a...))
}

// Warn is something a person should act on.
func Warn(format string, a ...any) {
	Stderr.Line("   " + Stderr.Style(Yellow, "! "+fmt.Sprintf(format, a...)))
}

// Hint is an explanation, dimmed.
func Hint(format string, a ...any) {
	Stderr.Line("     " + Stderr.Style(Dim, fmt.Sprintf(format, a...)))
}

// Copy prints a line that's meant to be copied, e.g. a key. It starts at the edge, and isn't broken.
func Copy(line string) { Stderr.Print(line + "\n") }

// Code styles a command or a path in running text.
func Code(s string) string { return Stderr.Style(Command, s) }

// Box prints a framed list of next steps. A `quoted` part of a line is a command, shown
// highlighted (and without the quotes).
func Box(title string, lines ...string) {
	plain := make([]string, len(lines))
	width := utf8.RuneCountInString(title) + 4

	for i, l := range lines {
		plain[i] = strings.ReplaceAll(l, "`", "")
		width = max(width, utf8.RuneCountInString(plain[i]))
	}

	edge := func(s string) string { return Stderr.Style(Heading, s) }

	var b strings.Builder

	b.WriteString("\n " + edge("╭─ ") + Stderr.Style(Bold, title) + " " + edge(strings.Repeat("─", width-utf8.RuneCountInString(title)-1)+"╮") + "\n")

	for i, l := range lines {
		pad := strings.Repeat(" ", width-utf8.RuneCountInString(plain[i]))
		b.WriteString(" " + edge("│") + " " + highlightCommands(l) + pad + " " + edge("│") + "\n")
	}

	b.WriteString(" " + edge("╰"+strings.Repeat("─", width+2)+"╯") + "\n")
	Stderr.Print(b.String())
}

func highlightCommands(l string) string {
	parts := strings.Split(l, "`")
	for i := 1; i < len(parts); i += 2 {
		parts[i] = Code(parts[i])
	}

	return strings.Join(parts, "")
}

// Style is Stderr's Style.
func Style(code, s string) string { return Stderr.Style(code, s) }

// Print is Stderr's Print.
func Print(text string) { Stderr.Print(text) }

// Line is Stderr's Line.
func Line(s string) { Stderr.Line(s) }
