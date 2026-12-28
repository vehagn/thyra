package setup

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// CmdCA makes this workspace's private CA (once) and a new server certificate for Thyra.
func CmdCA(fs *flag.FlagSet) cli.Run {
	keyType := fs.String("key-type", "", "the key type for a new CA, either ecdsa-p384 (default) or ecdsa-p256 (a CA that's already there keeps its own)")

	return func(_ context.Context, names []string) error {
		w, err := workspace.Find(".")
		if err != nil {
			return err
		}

		if len(names) == 0 {
			names = defaultCertNames(w.Context.Spec.Thyra.URL)
		}

		kt, err := keys.ParseKeyType(*keyType)
		if err != nil {
			return fmt.Errorf("--key-type: %w", err)
		}

		if have := keys.CAKeyType(w.File(workspace.CADir)); have != "" && *keyType != "" && have != kt {
			ui.Warn("Ignored --key-type, since the CA in .thyra/ca already has an %s key, and the boot media trust it", have)
		}

		if err := keys.PrivateCA(w.File(workspace.CADir), kt, names...); err != nil {
			return err
		}

		ui.Item(w.File(workspace.CADir)+"/", "ca.crt, and server.crt for "+strings.Join(names, ", ")+" (valid for 397 days, run thyra ca again to renew it)")
		ui.Warn("Make sure to back up ca.key, since the boot media only trust certificates signed by it")

		return nil
	}
}

// defaultCertNames are the names a certificate for Thyra at rawURL is for: its host,
// localhost and 127.0.0.1.
func defaultCertNames(rawURL string) []string {
	names := []string{}

	if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
		names = append(names, u.Hostname())
	}

	for _, n := range []string{"localhost", "127.0.0.1"} {
		if !slices.Contains(names, n) {
			names = append(names, n)
		}
	}

	return names
}
