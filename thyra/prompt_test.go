package main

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

	with := func(in string) *prompter {
		return &prompter{in: bufio.NewReader(strings.NewReader(in)), out: io.Discard, tty: true}
	}

	for in, want := range map[string]string{"\n": "y", "D\n": "d", "no\n": "n", "x\nn\n": "n", "n": "n", "": "", "x": ""} {
		if got, err := with(in).letter("Wipe them?", "Y/n/d"); got != want || errors.Is(err, errNoAnswer) != (want == "") {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}

	for _, def := range []bool{true, false} {
		if got, err := with("\n").yesNo("Start?", def); got != def || err != nil {
			t.Errorf("Enter: %t, %v; want %t", got, err, def)
		}

		if got, err := with("").yesNo("Start?", def); got || !errors.Is(err, errNoAnswer) {
			t.Errorf("no answer: %t, %v", got, err)
		}
	}
}
