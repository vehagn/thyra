package ui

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
	"unicode"

	"golang.org/x/term"
)

// Prompter asks questions on the terminal. With Yes set, or when standard input is not
// a terminal, every question takes its default and every confirmation is a yes (Yes) or
// an error (not a terminal), so scripts never hang on a question.
type Prompter struct {
	Yes bool
	In  *bufio.Reader
	Out io.Writer
	// TTY makes In count as a terminal, for tests.
	TTY bool
	// typing is the read of a line that LineWithin didn't wait for: the next question's answer.
	typing chan typed
	// Answers counts the lines that were typed.
	Answers int
}

// typed is a line from standard input.
type typed struct {
	line string
	err  error
}

// NewPrompter asks on the terminal that Thyra runs in.
func NewPrompter(yes bool) *Prompter {
	return &Prompter{Yes: yes, In: bufio.NewReader(os.Stdin), Out: os.Stderr}
}

// ErrInterrupted ends a run whose question was answered with Ctrl-C.
var ErrInterrupted = errors.New("interrupted")

// ErrNoAnswer ends a run whose input ended before a question that decides something: Ctrl-D isn't
// a yes.
var ErrNoAnswer = errors.New("stopped, since there was no answer")

// readLine reads an answer, or ends with ErrInterrupted on Ctrl-C. A command's own signal
// context catches SIGINT too, so without this the read would wait for Enter.
func (p *Prompter) readLine() (string, error) {
	line, _, err := p.LineWithin(nil)

	return line, err
}

// LineWithin is readLine until limit: ok is false when nothing was typed by then.
func (p *Prompter) LineWithin(limit <-chan time.Time) (line string, ok bool, err error) {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)

	defer signal.Stop(sig)

	if p.typing == nil {
		p.typing = make(chan typed, 1)

		go func(to chan<- typed) {
			line, err := p.In.ReadString('\n')
			to <- typed{line, err}
		}(p.typing)
	}

	select {
	case a := <-p.typing:
		p.typing = nil

		if a.err == nil {
			p.Answers++
		}

		return a.line, true, a.err
	case <-limit:
		return "", false, nil
	case <-sig:
		fmt.Fprintln(p.Out)

		return "", false, ErrInterrupted
	}
}

// ForgetTyped drops what was typed so far. A question that changes a machine often comes after a
// long wait, and what was typed during that would answer it before anybody has read it.
func (p *Prompter) ForgetTyped() {
	if p.TTY { // a test types all its answers at once
		return
	}

	_ = dropInput(int(os.Stdin.Fd())) // fails where it isn't a terminal, and nobody types there

	select {
	case <-p.typing:
		p.typing = nil
	default:
	}
}

// readSecret reads a line without echo, or ends with ErrInterrupted on Ctrl-C; either
// way the terminal gets its echo back.
func (p *Prompter) readSecret(fd int) ([]byte, error) {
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

		return nil, ErrInterrupted
	}
}

// Interactive reports whether there is somebody to ask.
func (p *Prompter) Interactive() bool {
	return !p.Yes && (p.TTY || term.IsTerminal(int(os.Stdin.Fd())))
}

// Ask asks for a value, with def as the answer to an empty line.
func (p *Prompter) Ask(question, def string) (string, error) {
	if !p.Interactive() {
		return def, nil
	}

	fmt.Fprint(p.Out, Question(question, def))

	line, err := p.readLine()
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}

	if line = strings.TrimSpace(line); line == "" {
		return def, nil
	}

	return line, nil
}

// AskValid asks until check accepts the answer: a typo costs a line, not the whole
// wizard. Without a terminal, or with --yes, a value check refuses is an error.
func (p *Prompter) AskValid(question, def string, check func(string) error) (string, error) {
	for {
		v, err := p.Ask(question, def)
		if err != nil {
			return "", err
		}

		err = check(v)
		if err == nil {
			return v, nil
		}

		if !p.Interactive() {
			return "", err
		}

		Warn("%v", err)
	}
}

// Choice is one answer to Choose: its name, and a line on what it means.
type Choice struct {
	Name, About string
	// Alone says that it can't be picked together with others (ChooseSeveral).
	Alone bool
}

// Choose asks for one of options, listed with numbers: its number or its name picks it,
// an empty line def. Without a def it asks until one is picked. Without a terminal, or with
// --yes, it is def.
func (p *Prompter) Choose(question string, options []Choice, def string) (string, error) {
	var defs []string
	if def != "" {
		defs = []string{def}
	}

	picks, err := p.choose(question, options, defs, false)
	if err != nil || len(picks) == 0 {
		return "", err
	}

	return picks[0], nil
}

// ChooseSeveral is Choose for one or more of options, in the order they're picked: numbers or names,
// with commas or spaces between them.
func (p *Prompter) ChooseSeveral(question string, options []Choice, def []string) ([]string, error) {
	var together []string

	for i, c := range options {
		if !c.Alone {
			together = append(together, strconv.Itoa(i+1))
		}
	}

	if len(together) < 2 {
		return p.choose(question, options, def, false)
	}

	return p.choose(fmt.Sprintf("%s (You can pick several, e.g. %s,%s)", question, together[0], together[1]), options, def, true)
}

func (p *Prompter) choose(question string, options []Choice, def []string, several bool) ([]string, error) {
	if !p.Interactive() {
		return def, nil
	}

	width := 0

	for _, c := range options {
		width = max(width, len(c.Name))
	}

	for i, c := range options {
		Say("     %s %s  %s", Stderr.Style(Bold, strconv.Itoa(i+1)+"."), Stderr.Style(Bold, fmt.Sprintf("%-*s", width, c.Name)),
			Stderr.Style(Dim, Hang(c.About, 10+width, Stderr.width())))
	}

	var numbers []string

	for _, d := range def {
		if i := slices.IndexFunc(options, func(c Choice) bool { return c.Name == d }); i >= 0 {
			numbers = append(numbers, strconv.Itoa(i+1))
		}
	}

	for {
		fmt.Fprint(p.Out, Question(question, strings.Join(numbers, ",")))

		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}

		answer := strings.ToLower(strings.TrimSpace(line))
		if answer == "" && len(def) > 0 {
			return def, nil
		}

		picks, wrong := pick(answer, options, several)
		if wrong == nil {
			return picks, nil
		}

		switch {
		case !errors.Is(err, io.EOF):
			Warn("%v", wrong)
		case len(def) > 0:
			return def, nil
		default:
			return nil, errors.New("no answer")
		}
	}
}

// pick is what an answer picks among options, or what's wrong with it.
func pick(answer string, options []Choice, several bool) ([]string, error) {
	answers := []string{answer}
	if several {
		answers = strings.FieldsFunc(answer, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	}

	var out []string

	for _, a := range answers {
		i := slices.IndexFunc(options, func(c Choice) bool { return c.Name == a })
		if n, err := strconv.Atoi(a); err == nil && n >= 1 && n <= len(options) {
			i = n - 1
		}

		switch {
		case i < 0:
			return nil, unclear(options, several)
		case options[i].Alone && len(answers) > 1:
			return nil, fmt.Errorf("You can't pick %s together with others", options[i].Name)
		case slices.Contains(out, options[i].Name):
			return nil, fmt.Errorf("You've picked %s twice", options[i].Name)
		}

		out = append(out, options[i].Name)
	}

	if len(out) == 0 {
		return nil, unclear(options, several)
	}

	return out, nil
}

func unclear(options []Choice, several bool) error {
	if several {
		return fmt.Errorf("Type numbers from 1 to %d, or the names, with commas between them", len(options))
	}

	return fmt.Errorf("Type a number from 1 to %d, or one of the names", len(options))
}

// decision reads the answer to a question that decides something. Enter takes the default, and
// the end of the input is no answer at all.
func (p *Prompter) decision() (string, error) {
	line, err := p.readLine()
	line = strings.TrimSpace(line)

	if errors.Is(err, io.EOF) {
		if err = nil; line == "" {
			fmt.Fprintln(p.Out)

			err = ErrNoAnswer
		}
	}

	return line, err
}

// Confirm asks a yes/no question whose default is yes. Not on a terminal and without
// --yes, it is an error that says what needed confirming.
func (p *Prompter) Confirm(question string) (bool, error) {
	if p.Yes {
		return true, nil
	}

	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return false, fmt.Errorf("we need an answer to %q. Run it on a terminal, or pass --yes", question)
	}

	fmt.Fprint(p.Out, Question(question, "Y/n"))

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

// YesNo asks a yes/no question with a default; without a terminal, or with --yes, it is
// the default.
func (p *Prompter) YesNo(question string, def bool) (bool, error) {
	if !p.Interactive() {
		return def, nil
	}

	hint := "y/N"
	if def {
		hint = "Y/n"
	}

	for {
		fmt.Fprint(p.Out, Question(question, hint))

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

		Warn("Type y or n")
	}
}

// Letter asks a question with a few one-letter answers, "Y/n/d" say: the one in upper case
// is the answer to an empty line.
func (p *Prompter) Letter(question, letters string) (string, error) {
	all := strings.Split(letters, "/")
	def := all[slices.IndexFunc(all, func(l string) bool { return l == strings.ToUpper(l) })]

	for {
		fmt.Fprint(p.Out, Question(question, letters))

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

		Warn("Type one of %s", strings.ToLower(strings.Join(all, ", ")))
	}
}

// Secret reads one line without echo on a terminal, or from standard input otherwise.
func (p *Prompter) Secret(question string) (string, error) {
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return "", err
		}

		return strings.TrimRight(line, "\r\n"), nil
	}

	fmt.Fprint(p.Out, Question(question, ""))

	data, err := p.readSecret(fd)
	fmt.Fprintln(p.Out)

	return string(data), err
}

// Question is a question, with its default dimmed: "? The cluster's name [homelab] › "
// on a terminal, "The cluster's name [homelab]: " otherwise.
func Question(question, def string) string {
	if !Stderr.Styled {
		if def != "" {
			return fmt.Sprintf("%s [%s]: ", question, def)
		}

		return question + ": "
	}

	line := "   " + Stderr.Style(Heading, "?") + " " + Stderr.Style(Bold, question)
	if def != "" {
		line += " " + Stderr.Style(Dim, "["+def+"]")
	}

	return line + Stderr.Style(Dim, " › ")
}
