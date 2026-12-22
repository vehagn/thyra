package main

import "golang.org/x/sys/unix"

// dropInput drops what was typed on a terminal and not read yet, with or without Enter.
func dropInput(fd int) error {
	const read = 1 // FREAD: what came in, not what goes out

	return unix.IoctlSetPointerInt(fd, unix.TIOCFLUSH, read)
}
