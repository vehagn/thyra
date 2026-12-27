package main

import (
	"fmt"

	"github.com/vehagn/thyra/thyra/ui"
)

// banner is a small door, θύρα, beside the name and version.
func banner(styled bool) string {
	door, name, dim, reset := "", "", "", ""
	if styled {
		door, name, dim, reset = ui.Door, ui.Bold, ui.Dim, ui.Reset
	}

	return fmt.Sprintf(`%[1]s ┌────┐%[4]s
%[1]s │    │%[4]s  %[2]sthyra%[4]s %[5]s
%[1]s │   ∘│%[4]s  %[3]sθύρα, door: Talos configs from git commits%[4]s
%[1]s │    │%[4]s  %[3]sTalos %[6]s%[4]s
%[1]s └────┘%[4]s

`, door, name, dim, reset, version, defaultTalosVersion())
}
