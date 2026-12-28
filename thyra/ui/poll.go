package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrGiveUp, wrapped in a check's error, ends a Poll at once: waiting longer won't help.
var ErrGiveUp = errors.New("giving up")

// Poll calls check every interval until it reports done, the timeout passes or ctx ends.
// what names the wait in messages; check's error is shown when it changes.
func Poll(ctx context.Context, what string, timeout, interval time.Duration, check func(context.Context) (bool, error)) error {
	deadline := time.Now().Add(timeout)
	last := ""
	s := Begin("%s %s", Style(Dim, "Waiting:"), what)

	for {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		done, err := check(callCtx)
		cancel()

		if done {
			s.Succeed("%s", what)

			return nil
		}

		if errors.Is(err, ErrGiveUp) {
			s.Fail("%s", what)

			return err
		}

		if err != nil && err.Error() != last {
			last = err.Error()
			s.Update("%s %s %s", Style(Dim, "Waiting:"), what, Style(Dim, "("+Truncate(last, 60)+")"))
		}

		if time.Now().After(deadline) {
			s.Fail("%s", what)

			return fmt.Errorf("gave up after %s. We were waiting for this: %s (%s)", Duration(timeout), what, cmp.Or(last, "not yet"))
		}

		select {
		case <-ctx.Done():
			s.End()

			return ctx.Err()
		case <-time.After(interval):
		}
	}
}
