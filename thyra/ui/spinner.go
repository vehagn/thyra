package ui

import (
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// Spinner shows that a slow step is under way, with the time it has taken.
type Spinner struct {
	t     *Terminal
	msg   string
	start time.Time
	frame int
	stop  chan struct{}
	done  chan struct{}
	once  sync.Once
}

var spinFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// Begin starts a spinner for a slow step. Not on a terminal it prints the step once.
func Begin(format string, a ...any) *Spinner {
	s := &Spinner{t: Stderr, msg: fmt.Sprintf(format, a...), start: time.Now()}

	if !Stderr.Live {
		Stderr.Line("   … " + s.msg)

		return s
	}

	s.stop, s.done = make(chan struct{}), make(chan struct{})

	Stderr.mu.Lock()
	if Stderr.spin == nil {
		Stderr.spin = s
		s.draw()
	}
	Stderr.mu.Unlock()

	go func() {
		defer close(s.done)

		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()

		for {
			select {
			case <-s.stop:
				return
			case <-tick.C:
				Stderr.mu.Lock()
				if Stderr.spin == s {
					s.frame++
					io.WriteString(Stderr.out, "\r\033[K")
					s.draw()
				}
				Stderr.mu.Unlock()
			}
		}
	}()

	return s
}

// draw writes the spinner's line; the caller holds the terminal's lock.
func (s *Spinner) draw() {
	elapsed := time.Since(s.start).Round(time.Second)
	line := "   " + s.t.Style(Cyan, spinFrames[s.frame%len(spinFrames)]) + " " + s.msg + " " + s.t.Style(Dim, elapsed.String())

	// A line wider than the terminal wraps, and \r would redraw only its last row.
	if width, _, err := term.GetSize(s.t.fd); err == nil && width > 10 {
		if plain := Plain(line); utf8.RuneCountInString(plain) >= width {
			line = string([]rune(plain)[:width-2]) + "…"
		}
	}

	io.WriteString(s.t.out, line)
}

// Update changes the spinner's text.
func (s *Spinner) Update(format string, a ...any) {
	Stderr.mu.Lock()
	s.msg = fmt.Sprintf(format, a...)
	Stderr.mu.Unlock()
}

// End stops the spinner. It may be called more than once (a deferred end after succeed).
func (s *Spinner) End() time.Duration {
	if s.stop != nil {
		s.once.Do(func() {
			close(s.stop)
			<-s.done

			Stderr.mu.Lock()
			if Stderr.spin == s {
				Stderr.spin = nil
				io.WriteString(Stderr.out, "\r\033[K")
			}
			Stderr.mu.Unlock()
		})
	}

	return time.Since(s.start).Round(time.Second)
}

// Succeed ends the spinner with a tick, and how long it took.
func (s *Spinner) Succeed(format string, a ...any) {
	took := s.End()
	Stderr.Line("   " + Stderr.Style(Green, "✓") + " " + fmt.Sprintf(format, a...) + " " + Stderr.Style(Dim, "("+took.String()+")"))
}

// Fail ends the spinner with a cross.
func (s *Spinner) Fail(format string, a ...any) {
	s.End()
	Stderr.Line("   " + Stderr.Style(Red, "✗ "+fmt.Sprintf(format, a...)))
}
