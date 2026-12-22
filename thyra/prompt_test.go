package main

import (
	"bufio"
	"io"
	"strings"
	"testing"
)

// Enter takes the answer in upper case, and so does the end of the input.
func TestLetter(t *testing.T) {
	for in, want := range map[string]string{"\n": "y", "D\n": "d", "no\n": "n", "x\nn\n": "n", "": "y", "x": "y"} {
		p := &prompter{in: bufio.NewReader(strings.NewReader(in)), out: io.Discard, tty: true}
		if got, err := p.letter("Wipe them?", "Y/n/d"); got != want || err != nil {
			t.Errorf("%q: %q, %v; want %q", in, got, err, want)
		}
	}
}
