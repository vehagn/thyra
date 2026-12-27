package main

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

// prompter asks questions on the terminal. With yes set, or when standard input is not
// a terminal, every question takes its default and every confirmation is a yes (yes) or
// an error (not a terminal), so scripts never hang on a question.
type prompter struct {
	yes bool
	in  *bufio.Reader
	out io.Writer
	// tty makes in count as a terminal, for tests.
	tty bool
	// typing is the read of a line that lineWithin didn't wait for: the next question's answer.
	typing chan typed
	// answers counts the lines that were typed.
	answers int
}

// typed is a line from standard input.
type typed struct {
	line string
	err  error
}

func newPrompter(yes bool) *prompter {
	return &prompter{yes: yes, in: bufio.NewReader(os.Stdin), out: os.Stderr}
}

// errInterrupted ends a run whose question was answered with Ctrl-C.
var errInterrupted = errors.New("interrupted")

// errNoAnswer ends a run whose input ended before a question that decides something: Ctrl-D isn't
// a yes.
var errNoAnswer = errors.New("stopped, since there was no answer")

// readLine reads an answer, or ends with errInterrupted on Ctrl-C. A command's own signal
// context catches SIGINT too, so without this the read would wait for Enter.
func (p *prompter) readLine() (string, error) {
	line, _, err := p.lineWithin(nil)

	return line, err
}

// lineWithin is readLine until limit: ok is false when nothing was typed by then.
func (p *prompter) lineWithin(limit <-chan time.Time) (line string, ok bool, err error) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	defer signal.Stop(sig)

	if p.typing == nil {
		p.typing = make(chan typed, 1)

		go func(to chan<- typed) {
			line, err := p.in.ReadString('\n')
			to <- typed{line, err}
		}(p.typing)
	}

	select {
	case a := <-p.typing:
		p.typing = nil

		if a.err == nil {
			p.answers++
		}

		return a.line, true, a.err
	case <-limit:
		return "", false, nil
	case <-sig:
		fmt.Fprintln(p.out)

		return "", false, errInterrupted
	}
}

// forgetTyped drops what was typed so far. A question that changes a machine often comes after a
// long wait, and what was typed during that would answer it before anybody has read it.
func (p *prompter) forgetTyped() {
	if p.tty { // a test types all its answers at once
		return
	}

	_ = dropInput(int(os.Stdin.Fd())) // fails where it isn't a terminal, and nobody types there

	select {
	case <-p.typing:
		p.typing = nil
	default:
	}
}

// readSecret reads a line without echo, or ends with errInterrupted on Ctrl-C; either
// way the terminal gets its echo back.
func (p *prompter) readSecret(fd int) ([]byte, error) {
	type answer struct {
		data []byte
		err  error
	}

	state, err := term.GetState(fd)
	if err != nil {
		return nil, err
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	defer signal.Stop(sig)

	got := make(chan answer, 1)

	go func() {
		data, err := term.ReadPassword(fd)
		got <- answer{data, err}
	}()

	select {
	case a := <-got:
		return a.data, a.err
	case <-sig:
		_ = term.Restore(fd, state)

		return nil, errInterrupted
	}
}

func (p *prompter) interactive() bool {
	return !p.yes && (p.tty || term.IsTerminal(int(os.Stdin.Fd())))
}

// ask asks for a value, with def as the answer to an empty line.
func (p *prompter) ask(question, def string) (string, error) {
	if !p.interactive() {
		return def, nil
	}

	fmt.Fprint(p.out, promptLine(question, def))

	line, err := p.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}

	if line = strings.TrimSpace(line); line == "" {
		return def, nil
	}

	return line, nil
}

// askValid asks until check accepts the answer: a typo costs a line, not the whole
// wizard. Without a terminal, or with --yes, a value check refuses is an error.
func (p *prompter) askValid(question, def string, check func(string) error) (string, error) {
	for {
		v, err := p.ask(question, def)
		if err != nil {
			return "", err
		}

		err = check(v)
		if err == nil {
			return v, nil
		}

		if !p.interactive() {
			return "", err
		}

		warnf("%v", err)
	}
}

// choice is one answer to choose: its name, and a line on what it means.
type choice struct{ name, about string }

// choose asks for one of options, listed with numbers: its number or its name picks it,
// an empty line def. Without a def it asks until one is picked. Without a terminal, or with
// --yes, it is def.
func (p *prompter) choose(question string, options []choice, def string) (string, error) {
	if !p.interactive() {
		return def, nil
	}

	defNumber, width := "", 0

	for _, c := range options {
		width = max(width, len(c.name))
	}

	for i, c := range options {
		n := strconv.Itoa(i + 1)
		if c.name == def {
			defNumber = n
		}

		say("     %s %s  %s", ui.style(styleBold, n+"."), ui.style(styleBold, fmt.Sprintf("%-*s", width, c.name)),
			ui.style(styleDim, hang(c.about, 10+width, ui.width())))
	}

	for {
		fmt.Fprint(p.out, promptLine(question, defNumber))

		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		answer := strings.ToLower(strings.TrimSpace(line))
		if answer == "" && def != "" {
			return def, nil
		}

		if n, err := strconv.Atoi(answer); err == nil && n >= 1 && n <= len(options) {
			return options[n-1].name, nil
		}

		for _, c := range options {
			if answer == c.name {
				return c.name, nil
			}
		}

		switch {
		case !errors.Is(err, io.EOF):
			warnf("Type a number from 1 to %d, or one of the names", len(options))
		case def != "":
			return def, nil
		default:
			return "", errors.New("no answer")
		}
	}
}

// decision reads the answer to a question that decides something. Enter takes the default, and
// the end of the input is no answer at all.
func (p *prompter) decision() (string, error) {
	line, err := p.readLine()
	line = strings.TrimSpace(line)

	if errors.Is(err, io.EOF) {
		if err = nil; line == "" {
			fmt.Fprintln(p.out)

			err = errNoAnswer
		}
	}

	return line, err
}

// confirm asks a yes/no question whose default is yes. Not on a terminal and without
// --yes, it is an error that says what needed confirming.
func (p *prompter) confirm(question string) (bool, error) {
	if p.yes {
		return true, nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf("we need an answer to %q. Run it on a terminal, or pass --yes", question)
	}

	fmt.Fprint(p.out, promptLine(question, "Y/n"))

	answer, err := p.decision()
	if err != nil {
		return false, err
	}

	switch strings.ToLower(answer) {
	case "", "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

// yesNo asks a yes/no question with a default; without a terminal, or with --yes, it is
// the default.
func (p *prompter) yesNo(question string, def bool) (bool, error) {
	if !p.interactive() {
		return def, nil
	}

	hint := "y/N"
	if def {
		hint = "Y/n"
	}

	for {
		fmt.Fprint(p.out, promptLine(question, hint))

		answer, err := p.decision()
		if err != nil {
			return false, err
		}

		switch strings.ToLower(answer) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}

		warnf("Type y or n")
	}
}

// letter asks a question with a few one-letter answers, "Y/n/d" say: the one in upper case
// is the answer to an empty line.
func (p *prompter) letter(question, letters string) (string, error) {
	all := strings.Split(letters, "/")
	def := all[slices.IndexFunc(all, func(l string) bool { return l == strings.ToUpper(l) })]

	for {
		fmt.Fprint(p.out, promptLine(question, letters))

		answer, err := p.decision()
		if err != nil {
			return "", err
		}

		answer = cmp.Or(answer, def)

		for _, l := range all {
			if strings.EqualFold(answer[:1], l) {
				return strings.ToLower(l), nil
			}
		}

		warnf("Type one of %s", strings.ToLower(strings.Join(all, ", ")))
	}
}

// secret reads one line without echo on a terminal, or from standard input otherwise.
func (p *prompter) secret(question string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		return strings.TrimRight(line, "\r\n"), nil
	}

	fmt.Fprint(p.out, promptLine(question, ""))

	data, err := p.readSecret(fd)
	fmt.Fprintln(p.out)

	return string(data), err
}

// promptLine is a question, with its default dimmed: "? The cluster's name [homelab] › "
// on a terminal, "The cluster's name [homelab]: " otherwise.
func promptLine(question, def string) string {
	if !ui.styled {
		if def != "" {
			return fmt.Sprintf("%s [%s]: ", question, def)
		}

		return question + ": "
	}

	line := "   " + ui.style(styleHeading, "?") + " " + ui.style(styleBold, question)
	if def != "" {
		line += " " + ui.style(styleDim, "["+def+"]")
	}

	return line + ui.style(styleDim, " › ")
}
