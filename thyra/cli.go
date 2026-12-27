package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"

	flag "github.com/spf13/pflag"
)

// dialError is why a server didn't answer, without the URL that was asked.
func dialError(err error) string {
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}

	if o, ok := errors.AsType[*net.OpError](err); ok {
		err = o.Err
	}

	if s, ok := errors.AsType[*os.SyscallError](err); ok {
		err = s.Err
	}

	return err.Error()
}

// version is Thyra's release, set at build time: -ldflags "-X main.version=v0.1.0". A
// build between releases has the last release and how far past it, as git describe says,
// or dev.
var version = "dev"

// cmdVersion prints Thyra's version and the Talos version it was built against (and
// thyra init uses by default); --talos prints only the latter, for scripts.
func cmdVersion(fs *flag.FlagSet) run {
	talos := fs.Bool("talos", false, "print only the Talos version")

	return func(_ context.Context, _ []string) error {
		if *talos {
			fmt.Println(defaultTalosVersion())

			return nil
		}

		details := "Talos " + defaultTalosVersion()
		if b := build(); b != "" {
			details += ", " + b
		}

		fmt.Printf("thyra %s (%s)\n", version, details)

		return nil
	}
}
