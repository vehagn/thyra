//go:build !linux

package hardware

import (
	"context"
	"errors"
)

// Options say how to collect a report.
type Options struct {
	Name  string
	Thyra string
	SMART bool
}

// Supported is whether a report can be collected here: only on Linux.
const Supported = false

// Collect needs Linux: boot the machine into any Linux and run it there.
func Collect(context.Context, Options) (*Report, error) {
	return nil, errors.New("thyra hardware report reads the machine it runs on, under Linux: boot the machine into a live Linux (Debian, Ubuntu, a rescue system) and run it there")
}
