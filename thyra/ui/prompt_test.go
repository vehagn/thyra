package ui

import (
	"bufio"
	"errors"
	"io"
	"strings"
	"testing"
)

// Enter takes the answer in upper case. The end of the input, or Ctrl-D, isn't an answer.
func TestDecisions(t *testing.T) {
	t.Parallel()

	with := func(in string) *Prompter {
		return &Prompter{In: bufio.NewReader(strings.NewReader(in)), Out: io.Discard, TTY: true}
	}

	for in, want := range map[string]string{"\n": "y", "D\n": "d", "no\n": "n", "x\nn\n": "n", "n": "n", "": "", "x": ""} {
		if got, err := with(in).Letter("Wipe them?", "Y/n/d"); got != want || errors.Is(err, ErrNoAnswer) != (want == "") {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}

	for _, def := range []bool{true, false} {
		if got, err := with("\n").YesNo("Start?", def); got != def || err != nil {
			t.Errorf("Enter: %t, %v; want %t", got, err, def)
		}

		if got, err := with("").YesNo("Start?", def); got || !errors.Is(err, ErrNoAnswer) {
			t.Errorf("no answer: %t, %v", got, err)
		}
	}
}
