package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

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

func (p *prompter) interactive() bool {
	return !p.yes && term.IsTerminal(int(os.Stdin.Fd()))
}

// ask asks for a value, with def as the answer to an empty line.
func (p *prompter) ask(question, def string) (string, error) {
	if !p.interactive() {
		return def, nil
	}

	if def != "" {
		fmt.Fprintf(p.out, "%s [%s]: ", question, def)
	} else {
		fmt.Fprintf(p.out, "%s: ", question)
	}

	line, err := p.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}

	if line = strings.TrimSpace(line); line == "" {
		return def, nil
	}

	return line, nil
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

	fmt.Fprintf(p.out, "%s [Y/n]: ", question)

	line, err := p.in.ReadString('\n')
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

// password reads a password twice without echo on a terminal, or once, as a line, from
// standard input otherwise.
func (p *prompter) password(question string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := p.in.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		return strings.TrimRight(line, "\r\n"), nil
	}

	fmt.Fprintf(p.out, "%s: ", question)

	first, err := term.ReadPassword(fd)
	fmt.Fprintln(p.out)

	if err != nil {
		return "", err
	}

	fmt.Fprint(p.out, "Again: ")

	again, err := term.ReadPassword(fd)
	fmt.Fprintln(p.out)

	if err != nil {
		return "", err
	}

	if string(first) != string(again) {
		return "", errors.New("the passwords differ")
	}

	return string(first), nil
}

// say prints a line of progress for a person to follow, on standard error.
func say(format string, a ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
}

// step prints a heading for a stage of a longer command.
func step(format string, a ...any) {
	if term.IsTerminal(int(os.Stderr.Fd())) {
		format = "\033[1m" + format + "\033[0m"
	}

	fmt.Fprintf(os.Stderr, "\n== "+format+"\n", a...)
}
