package ui

import (
	"golang.org/x/sys/unix"
)

// dropInput drops what was typed on a terminal and not read yet, with or without Enter.
func dropInput(fd int) error { return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH) }
