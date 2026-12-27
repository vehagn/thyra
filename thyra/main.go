// Command thyra brings up a Talos cluster from a git repository and keeps it in line with
// its commits, from your own machine.
//
// A machine boots Talos from its boot medium (a USB stick, an SD card, an eMMC) with
//
//	talos.config=https://<address>:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
//
// and keeps asking until thyra bootstrap, or thyra node add, hands it its config. Later changes
// are a commit, thyra plan and thyra sync.
package main

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"syscall"

	"github.com/vehagn/thyra/thyra/ui"
)

func main() {
	ctx, stop := signalContext()
	defer stop()

	if err := execute(ctx); err != nil {
		if errors.Is(err, ui.ErrInterrupted) || errors.Is(err, context.Canceled) {
			os.Exit(130) // as a shell reports a Ctrl-C
		}

		if code, ok := errors.AsType[exitCode](err); ok {
			os.Exit(int(code))
		}

		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}

	return fallback
}

// signalContext ends on the first Ctrl-C (or SIGTERM), so a command can stop what it is
// doing and clean up; a second one ends the process at once, as if nothing caught it.
func signalContext() (context.Context, context.CancelFunc) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	go func() {
		<-ctx.Done()
		stop()
	}()

	return ctx, stop
}
