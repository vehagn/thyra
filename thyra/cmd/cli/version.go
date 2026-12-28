package cli

import (
	"context"
	"fmt"
	"runtime/debug"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/ui"
)

// Version is Thyra's release, set at build time: -ldflags "-X github.com/vehagn/thyra/thyra/cmd/cli.Version=v0.1.0". A
// build between releases has the last release and how far past it, as git describe says,
// or dev.
var Version = "dev"

// CmdVersion prints Thyra's version and the Talos version it was built against (and
// thyra init uses by default); --talos prints only the latter, for scripts.
func CmdVersion(fs *flag.FlagSet) Run {
	talos := fs.Bool("talos", false, "print only the Talos version")

	return func(_ context.Context, _ []string) error {
		if *talos {
			fmt.Println(distro.DefaultTalosVersion())

			return nil
		}

		details := "Talos " + distro.DefaultTalosVersion()
		if b := build(); b != "" {
			details += ", " + b
		}

		fmt.Printf("thyra %s (%s)\n", Version, details)

		return nil
	}
}

// Banner is a small door, θύρα, beside the name and version.
func Banner(styled bool) string {
	door, name, dim, reset := "", "", "", ""
	if styled {
		door, name, dim, reset = ui.Door, ui.Bold, ui.Dim, ui.Reset
	}

	return fmt.Sprintf(`%[1]s ┌────┐%[4]s
%[1]s │    │%[4]s  %[2]sthyra%[4]s %[5]s
%[1]s │   ∘│%[4]s  %[3]sθύρα, door: Talos configs from git commits%[4]s
%[1]s │    │%[4]s  %[3]sTalos %[6]s%[4]s
%[1]s └────┘%[4]s

`, door, name, dim, reset, Version, distro.DefaultTalosVersion())
}

// build says which build of Thyra this is, for thyra version: the commit Go stamped it
// with and that commit's date, and whether the checkout had changes. A build outside a
// git checkout (go install of a module version) has neither, and says nothing.
func build() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}

	var commit, date string

	var modified bool

	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			commit = s.Value
		case "vcs.time":
			date, _, _ = strings.Cut(s.Value, "T")
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}

	if commit == "" {
		return ""
	}

	parts := []string{"commit " + commit[:min(12, len(commit))]}
	if date != "" {
		parts = append(parts, date)
	}

	if modified {
		parts = append(parts, "with local changes")
	}

	return strings.Join(parts, ", ")
}
