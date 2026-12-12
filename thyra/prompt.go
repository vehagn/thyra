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

	fmt.Fprint(p.out, promptLine(question, def))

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

	fmt.Fprint(p.out, promptLine(question, "Y/n"))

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

	fmt.Fprint(p.out, promptLine(question, hint))

	line, err := p.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}

	switch strings.ToLower(strings.TrimSpace(line)) {
	case "":
		return def, nil
	case "y", "yes":
		return true, nil
	default:
		return false, nil
	}
}

// secret reads one line without echo on a terminal, or from standard input otherwise.
func (p *prompter) secret(question string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := p.in.ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		return strings.TrimRight(line, "\r\n"), nil
	}

	fmt.Fprint(p.out, promptLine(question, ""))

	data, err := term.ReadPassword(fd)
	fmt.Fprintln(p.out)

	return string(data), err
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

	fmt.Fprint(p.out, promptLine(question, ""))

	first, err := term.ReadPassword(fd)
	fmt.Fprintln(p.out)

	if err != nil {
		return "", err
	}

	fmt.Fprint(p.out, promptLine("Again", ""))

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
