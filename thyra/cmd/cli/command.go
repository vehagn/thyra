// Package cli has what the commands share: how one is made from its flags, the names they take, and what
// they say when those don't fit.
//
// thyra version is here as well: the version is one more thing that they share.
package cli

import (
	"context"
	"errors"
	"strings"

	"github.com/spf13/cobra"
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// Run is what a command does with its arguments, once its flags are parsed. ctx ends on Ctrl-C.
type Run func(ctx context.Context, args []string) error

// RunIn is a run in a cluster's repository.
type RunIn func(ctx context.Context, w *workspace.Workspace, args []string) error

// Command is a command. setup adds its flags, and returns what it does. usage is its help: a line
// on how to write it, and after an empty line the rest.
func Command[R Run | RunIn](use, short, usage string, setup func(*flag.FlagSet) R) *cobra.Command {
	c := &cobra.Command{Use: use, Short: short}

	if _, about, ok := strings.Cut(usage, "\n\n"); ok {
		c.Long = strings.TrimSpace(about)
	}

	switch r := any(setup(c.Flags())).(type) {
	case Run:
		c.RunE = func(c *cobra.Command, args []string) error { return r(c.Context(), args) }
	case RunIn:
		c.RunE = func(c *cobra.Command, args []string) error {
			w, err := workspace.Find(".")
			if err != nil {
				return err
			}

			return r(c.Context(), w, args)
		}
	}

	return c
}

// IsInterrupt is a run ended by Ctrl-C, at a question or while it worked.
func IsInterrupt(err error) bool {
	return errors.Is(err, ui.ErrInterrupted) || errors.Is(err, context.Canceled)
}
