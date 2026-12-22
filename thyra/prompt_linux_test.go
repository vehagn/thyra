package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// What was typed before a question that wipes something, while a machine booted say, isn't the
// answer to it: not a whole line, nor a y that Enter would turn into a yes.
func TestForgetTyped(t *testing.T) {
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no terminals here:", err)
	}
	defer keyboard.Close()

	n, err := unix.IoctlGetInt(int(keyboard.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}

	if err := unix.IoctlSetPointerInt(int(keyboard.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}

	terminal, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()

	stdin := os.Stdin
	os.Stdin = terminal

	defer func() { os.Stdin = stdin }()

	// typeKeys waits for the echo: then the terminal has them.
	typeKeys := func(keys string) {
		if _, err := keyboard.WriteString(keys); err != nil {
			t.Fatal(err)
		}

		if _, err := io.ReadFull(keyboard, make([]byte, len(strings.ReplaceAll(keys, "\n", "\r\n")))); err != nil {
			t.Fatal(err)
		}
	}

	p := newPrompter(false)
	p.out = io.Discard

	for _, early := range []string{"y\n", "y", "y\ny"} {
		typeKeys(early)
		p.forgetTyped()
		typeKeys("\n")

		if answer, err := p.letter("Wipe it?", "y/N/p"); err != nil || answer != "n" {
			t.Errorf("%q before the question answers it with %q (%v)", early, answer, err)
		}
	}
}
