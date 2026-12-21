package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"
)

// prompter asks questions on the terminal. With yes set, or when standard input is not
// a terminal, every question takes its default and every confirmation is a yes (yes) or
// an error (not a terminal), so scripts never hang on a question.
type prompter struct {
	yes bool
	in  *bufio.Reader
	out io.Writer
}

func newPrompter(yes bool) *prompter {
	return &prompter{yes: yes, in: bufio.NewReader(os.Stdin), out: os.Stderr}
}

// errInterrupted ends a run whose question was answered with Ctrl-C.
var errInterrupted = errors.New("interrupted")

// readLine reads an answer, or ends with errInterrupted on Ctrl-C. A command's own signal
// context catches SIGINT too, so without this the read would wait for Enter.
func (p *prompter) readLine() (string, error) {
	type answer struct {
		line string
		err  error
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	defer signal.Stop(sig)

	got := make(chan answer, 1)

	go func() {
		line, err := p.in.ReadString('\n')
		got <- answer{line, err}
	}()

	select {
	case a := <-got:
		return a.line, a.err
	case <-sig:
		fmt.Fprintln(p.out)

		return "", errInterrupted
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
	return !p.yes && term.IsTerminal(int(os.Stdin.Fd()))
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
// an empty line def. Without a terminal, or with --yes, it is def.
func (p *prompter) choose(question string, options []choice, def string) (string, error) {
	if !p.interactive() {
		return def, nil
	}

	defNumber := ""

	for i, c := range options {
		n := strconv.Itoa(i + 1)
		if c.name == def {
			defNumber = n
		}

		say("     %s %s  %s", ui.style(styleBold, n+"."), ui.style(styleBold, c.name), ui.style(styleDim, c.about))
	}

	for {
		fmt.Fprint(p.out, promptLine(question, defNumber))

		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		answer := strings.ToLower(strings.TrimSpace(line))
		if answer == "" {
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

		if errors.Is(err, io.EOF) {
			return def, nil
		}

		warnf("%q: answer 1 to %d, or a name", answer, len(options))
	}
}

// confirm asks a yes/no question whose default is yes. Not on a terminal and without
// --yes, it is an error that says what needed confirming.
func (p *prompter) confirm(question string) (bool, error) {
	if p.yes {
		return true, nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf("%s: run it on a terminal, or pass --yes", question)
	}

	fmt.Fprint(p.out, promptLine(question, "Y/n"))

	line, err := p.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}

	switch strings.ToLower(strings.TrimSpace(line)) {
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

		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}

		switch strings.ToLower(strings.TrimSpace(line)) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}

		if errors.Is(err, io.EOF) {
			return def, nil
		}

		warnf("y or n, please")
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

// password reads a new password twice without echo on a terminal, until both match and
// check accepts it; or once, as a line, from standard input otherwise. check may be nil.
func (p *prompter) password(question string, check func(string) error) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		pw := strings.TrimRight(line, "\r\n")
		if check != nil {
			if err := check(pw); err != nil {
				return "", err
			}
		}

		return pw, nil
	}

	for {
		fmt.Fprint(p.out, promptLine(question, ""))

		first, err := p.readSecret(fd)
		fmt.Fprintln(p.out)

		if err != nil {
			return "", err
		}

		if check != nil {
			if err := check(string(first)); err != nil {
				warnf("%v", err)

				continue
			}
		}

		fmt.Fprint(p.out, promptLine("Again", ""))

		again, err := p.readSecret(fd)
		fmt.Fprintln(p.out)

		if err != nil {
			return "", err
		}

		if string(first) == string(again) {
			return string(first), nil
		}

		warnf("the two differ: once more")
	}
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
