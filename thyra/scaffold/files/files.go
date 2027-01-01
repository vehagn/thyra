// Package files has what every new cluster repository starts with, as templates (package
// internal/templates).
package files

import "embed"

//go:embed machineconfig bootstrap
var FS embed.FS
