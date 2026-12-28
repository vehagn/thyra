package cli

import (
	"encoding/json"
	"fmt"
	"io"

	flag "github.com/spf13/pflag"
)

// OutputFlag adds --output text|json.
func OutputFlag(fs *flag.FlagSet) *string {
	return fs.String("output", "text", "text or json")
}

// CheckOutput checks what --output was given.
func CheckOutput(o string) error {
	if o != "text" && o != "json" {
		return fmt.Errorf("--output %q: want text or json", o)
	}

	return nil
}

// ExitCode ends a command with a code other than 1, and nothing printed.
type ExitCode int

func (e ExitCode) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// WriteJSON writes v as indented JSON, for --output json.
func WriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")

	return enc.Encode(v)
}
