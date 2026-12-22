package main

import (
	"os"
	"os/exec"
	"runtime"
	"strconv"
)

// stayAwake keeps a Mac from going to sleep by itself for as long as Thyra runs: it would lose the
// machines in the middle of a bootstrap or a sync. Closing the lid still puts it to sleep.
func stayAwake() {
	if runtime.GOOS != "darwin" {
		return
	}

	// It ends with this process (-w), and without it nothing else is different.
	if c := exec.Command("caffeinate", "-i", "-w", strconv.Itoa(os.Getpid())); c.Start() == nil {
		go func() { _ = c.Wait() }()
	}
}
