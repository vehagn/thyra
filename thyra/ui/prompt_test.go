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

// Several can be picked by number or name, and come in the order you picked them.
func TestChooseSeveral(t *testing.T) {
	t.Parallel()

	options := []Choice{{Name: "none", Alone: true}, {Name: "h5"}, {Name: "gpu"}, {Name: "custom"}}

	for in, want := range map[string]string{
		"\n": "none", "": "none", "2\n": "h5", "2,3\n": "h5 gpu", "gpu, h5\n": "gpu h5", "3 custom,\n": "gpu custom",
		// Asked again until the answer makes sense.
		"1,2\n3\n": "gpu", "2,h5\n3\n": "gpu", "2,5\n3\n": "gpu", ",\n3\n": "gpu", "1\n": "none",
	} {
		var out strings.Builder

		p := &Prompter{In: bufio.NewReader(strings.NewReader(in)), Out: &out, TTY: true}

		got, err := p.ChooseSeveral("Which?", options, []string{"none"})
		if s := strings.Join(got, " "); s != want || err != nil {
			t.Errorf("%q: %q, %v; want %q", in, s, err, want)
		}

		if !strings.Contains(out.String(), "Which? (You can pick several, e.g. 2,3)") {
			t.Errorf("it doesn't say that you can pick several: %s", out.String())
		}
	}

	// With only one that goes together with others, there's nothing to say about that.
	var out strings.Builder

	p := &Prompter{In: bufio.NewReader(strings.NewReader("1,2\n2\n")), Out: &out, TTY: true}
	if got, err := p.ChooseSeveral("Which?", options[:2], nil); err != nil || len(got) != 1 || got[0] != "h5" || strings.Contains(out.String(), "several") {
		t.Errorf("%q, %v: %s", got, err, out.String())
	}
}
