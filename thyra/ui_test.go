package main

import (
	"bytes"
	"testing"
)

// TestSpinnerEndTwice: bootstrap defers end() after a step that already succeeded; on a
// terminal the second end used to close a closed channel and panic.
func TestSpinnerEndTwice(t *testing.T) {
	saved := ui
	t.Cleanup(func() { ui = saved })

	var out bytes.Buffer
	ui = &terminal{out: &out, fd: -1, live: true}

	s := begin("waiting")
	s.succeed("done")
	s.end()
	s.fail("again")

	f := begin("other")
	f.fail("no")
	f.end()
}

// Long lines break between words, under the text of the first, and styles don't count.
func TestWrap(t *testing.T) {
	t.Parallel()

	for _, c := range []struct{ in, want string }{
		{"   ! a machine that is off", "   ! a machine\n     that is off"},
		{"   \033[33m! a machine that is off\033[0m", "   \033[33m! a machine\n     that is off\033[0m"},
		{"short", "short"},
		{"/a/path/that/is/longer/than/that and more", "/a/path/that/is/longer/than/that\nand more"},
	} {
		if got := wrap(c.in, 18); got != c.want {
			t.Errorf("got\n%q\nwant\n%q", got, c.want)
		}
	}

	if got := hang("not one but four words", 4, 24); got != "not one but four\n    words" {
		t.Errorf("%q", got)
	}
}
