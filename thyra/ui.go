package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// More styles, beside those of the help text.
const (
	styleOK   = "\033[32m" // green
	styleWarn = "\033[33m" // yellow
	styleErr  = "\033[31m" // red
	styleInfo = "\033[36m" // cyan
	styleMore = "\033[35m" // magenta
	styleDir  = "\033[1;34m"
)

// terminal is what a person sees on standard error during init, bootstrap and the other
// commands that take a while: sections, ticks, warnings, a box of next steps, and a
// spinner for slow steps. Styled follows colour (NO_COLOR, TERM=dumb, FORCE_COLOR); live
// is a terminal, where a spinner redraws in place. Elsewhere (a CI log, a pipe) every
// line is printed once, plain.
type terminal struct {
	mu     sync.Mutex
	out    io.Writer
	fd     int
	styled bool
	live   bool
	spin   *spinner
}

var ui = newTerminal(os.Stderr)

func newTerminal(f *os.File) *terminal {
	return &terminal{
		out:    f,
		fd:     int(f.Fd()),
		styled: colour(f),
		live:   term.IsTerminal(int(f.Fd())) && os.Getenv("TERM") != "dumb",
	}
}

// style wraps s in an ANSI style when the terminal is styled.
func (t *terminal) style(code, s string) string {
	if !t.styled || s == "" {
		return s
	}

	return code + s + styleReset
}

// print writes text, which ends in a newline, above a running spinner.
func (t *terminal) print(text string) {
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

func (t *terminal) line(s string) {
	if width := t.width(); width > 0 {
		s = wrap(s, width)
	}

	t.print(s + "\n")
}

// width is how many columns the terminal has, or 0 when it isn't one.
func (t *terminal) width() int {
	if width, _, err := term.GetSize(t.fd); t.live && err == nil {
		return width
	}

	return 0
}

// hang wraps text that starts at a column, and keeps it there.
func hang(text string, at, width int) string {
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
		plain := []rune(ansi.ReplaceAllString(l, ""))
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
			n := utf8.RuneCountInString(ansi.ReplaceAllString(word, ""))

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

// say prints a line for a person to follow.
func say(format string, a ...any) { ui.line(fmt.Sprintf(format, a...)) }

// section starts a stage of a longer command.
func section(format string, a ...any) {
	title := fmt.Sprintf(format, a...)
	if ui.styled {
		ui.line("\n" + ui.style(styleHeading, "▸ ") + ui.style(styleBold, title))

		return
	}

	ui.line("\n== " + title)
}

// okf reports something done.
func okf(format string, a ...any) {
	ui.line("   " + ui.style(styleOK, "✓") + " " + fmt.Sprintf(format, a...))
}

// item reports a thing made: its name, and what it is, dimmed.
func item(name, what string) {
	ui.line("   " + ui.style(styleOK, "✓") + " " + ui.style(styleBold, name) + "  " + ui.style(styleDim, what))
}

// infof is a line of context.
func infof(format string, a ...any) {
	ui.line("   " + ui.style(styleDim, "·") + " " + fmt.Sprintf(format, a...))
}

// warnf is something a person should act on.
func warnf(format string, a ...any) {
	ui.line("   " + ui.style(styleWarn, "! "+fmt.Sprintf(format, a...)))
}

// hintf is an explanation, dimmed.
func hintf(format string, a ...any) {
	ui.line("     " + ui.style(styleDim, fmt.Sprintf(format, a...)))
}

// code styles a command or a path in running text.
func code(s string) string { return ui.style(styleCommand, s) }

// fileTree prints files, as paths relative to the repository, as a tree.
func fileTree(files []string) {
	if len(files) == 0 {
		return
	}

	files = slices.Clone(files)
	slices.Sort(files)

	noun := "files"
	if len(files) == 1 {
		noun = "file"
	}

	var b strings.Builder

	fmt.Fprintf(&b, "   %s Wrote %d %s\n", ui.style(styleOK, "✓"), len(files), noun)
	writeTree(&b, buildTree(files), "     ")
	ui.print(b.String())
}

type treeNode struct {
	name     string
	children []*treeNode
}

func buildTree(files []string) *treeNode {
	root := &treeNode{}

	for _, f := range files {
		n := root

		for _, part := range strings.Split(path.Clean(f), "/") {
			i := slices.IndexFunc(n.children, func(c *treeNode) bool { return c.name == part })
			if i < 0 {
				n.children = append(n.children, &treeNode{name: part})
				i = len(n.children) - 1
			}

			n = n.children[i]
		}
	}

	return root
}

func writeTree(b *strings.Builder, n *treeNode, indent string) {
	// One folder at the top (machineconfig/) is shown as the root.
	top := n.children
	if len(top) == 1 && len(top[0].children) > 0 {
		b.WriteString(indent + ui.style(styleDir, top[0].name+"/") + "\n")
		top = top[0].children
	}

	var walk func(nodes []*treeNode, prefix string)

	walk = func(nodes []*treeNode, prefix string) {
		for i, c := range nodes {
			branch, next := "├── ", "│   "
			if i == len(nodes)-1 {
				branch, next = "└── ", "    "
			}

			name := c.name
			if len(c.children) > 0 {
				name = ui.style(styleDir, name+"/")
			}

			b.WriteString(indent + ui.style(styleDim, prefix+branch) + name + "\n")
			walk(c.children, prefix+next)
		}
	}

	walk(top, "")
}

// box prints a framed list of next steps. A `quoted` part of a line is a command, shown
// highlighted (and without the quotes).
func box(title string, lines ...string) {
	plain := make([]string, len(lines))
	width := utf8.RuneCountInString(title) + 4

	for i, l := range lines {
		plain[i] = strings.ReplaceAll(l, "`", "")
		width = max(width, utf8.RuneCountInString(plain[i]))
	}

	edge := func(s string) string { return ui.style(styleHeading, s) }

	var b strings.Builder

	b.WriteString("\n " + edge("╭─ ") + ui.style(styleBold, title) + " " + edge(strings.Repeat("─", width-utf8.RuneCountInString(title)-1)+"╮") + "\n")

	for i, l := range lines {
		pad := strings.Repeat(" ", width-utf8.RuneCountInString(plain[i]))
		b.WriteString(" " + edge("│") + " " + highlightCommands(l) + pad + " " + edge("│") + "\n")
	}

	b.WriteString(" " + edge("╰"+strings.Repeat("─", width+2)+"╯") + "\n")
	ui.print(b.String())
}

func highlightCommands(l string) string {
	parts := strings.Split(l, "`")
	for i := 1; i < len(parts); i += 2 {
		parts[i] = code(parts[i])
	}

	return strings.Join(parts, "")
}

// spinner shows that a slow step is under way, with the time it has taken.
type spinner struct {
	t     *terminal
	msg   string
	start time.Time
	frame int
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// begin starts a spinner for a slow step. Not on a terminal it prints the step once.
func begin(format string, a ...any) *spinner {
	s := &spinner{t: ui, msg: fmt.Sprintf(format, a...), start: time.Now()}

	if !ui.live {
		ui.line("   … " + s.msg)

		return s
	}

	s.stop, s.done = make(chan struct{}), make(chan struct{})

	ui.mu.Lock()
	if ui.spin == nil {
		ui.spin = s
		s.draw()
	}
	ui.mu.Unlock()

	go func() {
		defer close(s.done)

		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()

		for {
			select {
			case <-s.stop:
				return
			case <-tick.C:
				ui.mu.Lock()
				if ui.spin == s {
					s.frame++
					io.WriteString(ui.out, "\r\033[K")
					s.draw()
				}
				ui.mu.Unlock()
			}
		}
	}()

	return s
}

// draw writes the spinner's line; the caller holds the terminal's lock.
func (s *spinner) draw() {
	elapsed := time.Since(s.start).Round(time.Second)
	line := "   " + s.t.style(styleInfo, spinFrames[s.frame%len(spinFrames)]) + " " + s.msg + " " + s.t.style(styleDim, elapsed.String())

	// A line wider than the terminal wraps, and \r would redraw only its last row.
	if width, _, err := term.GetSize(s.t.fd); err == nil && width > 10 {
		if plain := ansi.ReplaceAllString(line, ""); utf8.RuneCountInString(plain) >= width {
			line = string([]rune(plain)[:width-2]) + "…"
		}
	}

	io.WriteString(s.t.out, line)
}

var ansi = regexp.MustCompile(`\033\[[0-9;]*m`)

// update changes the spinner's text.
func (s *spinner) update(format string, a ...any) {
	ui.mu.Lock()
	s.msg = fmt.Sprintf(format, a...)
	ui.mu.Unlock()
}

// end stops the spinner. It may be called more than once (a deferred end after succeed).
func (s *spinner) end() time.Duration {
	if s.stop != nil {
		s.once.Do(func() {
			close(s.stop)
			<-s.done

			ui.mu.Lock()
			if ui.spin == s {
				ui.spin = nil
				io.WriteString(ui.out, "\r\033[K")
			}
			ui.mu.Unlock()
		})
	}

	return time.Since(s.start).Round(time.Second)
}

// succeed ends the spinner with a tick, and how long it took.
func (s *spinner) succeed(format string, a ...any) {
	took := s.end()
	ui.line("   " + ui.style(styleOK, "✓") + " " + fmt.Sprintf(format, a...) + " " + ui.style(styleDim, "("+took.String()+")"))
}

// fail ends the spinner with a cross.
func (s *spinner) fail(format string, a ...any) {
	s.end()
	ui.line("   " + ui.style(styleErr, "✗ "+fmt.Sprintf(format, a...)))
}

// logHandler shows a sync's log for a person: the machine first, then the message, then
// the other attributes dimmed; a diff is shown coloured, below. Not on a terminal, logs
// stay slog's key=value text, for a CI log.
func logHandler() slog.Handler {
	if !ui.styled {
		return slog.NewTextHandler(os.Stderr, nil)
	}

	return &prettyHandler{}
}

type prettyHandler struct {
	attrs []slog.Attr
}

func (h *prettyHandler) Enabled(_ context.Context, l slog.Level) bool { return l >= slog.LevelInfo }

func (h *prettyHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &prettyHandler{attrs: append(slices.Clone(h.attrs), attrs...)}
}

func (h *prettyHandler) WithGroup(string) slog.Handler { return h }

func (h *prettyHandler) Handle(_ context.Context, r slog.Record) error {
	mark := ui.style(styleDim, "·")

	switch {
	case r.Level >= slog.LevelError:
		mark = ui.style(styleErr, "✗")
	case r.Level >= slog.LevelWarn:
		mark = ui.style(styleWarn, "!")
	}

	var machine, diff string

	var rest []string

	add := func(a slog.Attr) bool {
		switch a.Key {
		case "machine":
			machine = a.Value.String()
		case "diff":
			diff = a.Value.String()
		default:
			rest = append(rest, a.Key+"="+a.Value.String())
		}

		return true
	}

	for _, a := range h.attrs {
		add(a)
	}

	r.Attrs(add)

	line := "   " + mark + " "
	if machine != "" {
		line += ui.style(styleBold, machine) + "  "
	}

	line += r.Message
	if len(rest) > 0 {
		line += "  " + ui.style(styleDim, strings.Join(rest, " "))
	}

	text := line + "\n"

	if diff != "" {
		for l := range strings.Lines(styleDiff(ui, diff)) {
			text += "       " + l
		}

		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
	}

	ui.print(text)

	return nil
}

// truncate shortens s to at most n runes, marking the cut with "...".
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}

	return string(r[:n]) + "..."
}
