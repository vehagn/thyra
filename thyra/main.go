// Command thyra brings up a Talos cluster from a git repository and keeps it in line with
// signed commits, from your own machine.
//
// A machine boots Talos from its boot medium (a USB stick, an SD card, an eMMC) with
//
//	talos.config=https://<address>:8443/v1/config?uuid=${uuid}&serial=${serial}&mac=${mac}&token=<per-node token>
//
// and keeps asking until thyra serve (or thyra bootstrap, which runs it) hands it its
// config. thyra serve holds the cluster's secrets in memory for as long as it runs; it
// never writes a config to disk. Later changes are a signed commit, thyra plan and
// thyra sync.
package main

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"
)

func main() {
	if err := execute(context.Background()); err != nil {
		if errors.Is(err, errInterrupted) || errors.Is(err, context.Canceled) {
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

// envParsed is the parsed value of an environment variable, or fallback if it is unset
// or does not parse.
func envParsed[T any](key string, fallback T, parse func(string) (T, error)) T {
	if v := os.Getenv(key); v != "" {
		if parsed, err := parse(v); err == nil {
			return parsed
		}
	}

	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	return envParsed(key, fallback, time.ParseDuration)
}

func envInt(key string, fallback int) int {
	return envParsed(key, fallback, strconv.Atoi)
}
