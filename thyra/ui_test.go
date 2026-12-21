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
