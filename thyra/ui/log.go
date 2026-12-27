package ui

import (
	"context"
	"log/slog"
	"os"
	"slices"
	"strings"
)

// LogHandler shows a sync's log for a person: the machine first, then the message, then
// the other attributes dimmed; a diff is shown coloured, below. Not on a terminal, logs
// stay slog's key=value text, for a CI log.
func LogHandler() slog.Handler {
	if !Stderr.Styled {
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
	Log(r, h.attrs)

	return nil
}

// Log shows a line of a log, with the attributes that its logger has, the way LogHandler does it on
// a terminal.
func Log(r slog.Record, attrs []slog.Attr) {
	mark := Stderr.Style(Dim, "·")

	switch {
	case r.Level >= slog.LevelError:
		mark = Stderr.Style(Red, "✗")
	case r.Level >= slog.LevelWarn:
		mark = Stderr.Style(Yellow, "!")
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

	for _, a := range attrs {
		add(a)
	}

	r.Attrs(add)

	line := "   " + mark + " "
	if machine != "" {
		line += Stderr.Style(Bold, machine) + "  "
	}

	line += r.Message
	if len(rest) > 0 {
		line += "  " + Stderr.Style(Dim, strings.Join(rest, " "))
	}

	text := line + "\n"

	if diff != "" {
		for l := range strings.Lines(Diff(Stderr, diff)) {
			text += "       " + l
		}

		if !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
	}

	Stderr.Print(text)
}
