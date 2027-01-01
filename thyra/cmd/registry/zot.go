package registry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/imager"
	"github.com/vehagn/thyra/thyra/internal/host"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// zotFlags are thyra zot config's (and up's) flags.
func zotFlags(fs *flag.FlagSet) (address *string, upstreams *[]string) {
	address = fs.String("address", "", "Where the machines reach zot, host or host:port (port "+zot.DefaultPort+"); default: this machine's address, or the one set before")
	upstreams = fs.StringArray("upstream", nil, "Another registry to cache, besides "+strings.Join(zot.DefaultUpstreams, ", ")+
		" and the installer's: a host, or http://host:port for one without TLS (repeatable)")

	return address, upstreams
}

// CmdZotConfig writes zot's settings in .thyra/zot and the machines' mirrors in common/.
func CmdZotConfig(fs *flag.FlagSet) cli.RunIn {
	address, upstreams := zotFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		ui.Section("Registry cache")

		c, err := ConfigureZot(w, *address, *upstreams)
		if err != nil {
			return err
		}

		c.Say()

		return nil
	}
}

// CmdZotUp sets zot up (when it isn't yet, or with flags) and runs it here.
func CmdZotUp(fs *flag.FlagSet) cli.RunIn {
	address, upstreams := zotFlags(fs)

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		ui.Section("Registry cache")

		c, err := ConfigureZot(w, *address, *upstreams)
		if err != nil {
			return err
		}

		c.Say()

		return StartZot(ctx, w)
	}
}

// CmdZotDown stops and removes zot's container; its data stays in .thyra/zot/data.
func CmdZotDown(fs *flag.FlagSet) cli.RunIn {
	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		engine, err := imager.Engine()
		if err != nil {
			return err
		}

		name := container(engine, w)

		if out, err := exec.Command(engine, "rm", "-f", name).CombinedOutput(); err != nil {
			return fmt.Errorf("%s rm: %w\n%s", engine, err, strings.TrimSpace(string(out)))
		}

		ui.OK("Stopped zot. Its images are still in .thyra/zot/data")
		ui.Hint("The machines now pull straight from the registries. If you don't want to use zot any more, delete %s, commit the change, and run thyra sync", w.Path("common", MirrorsFile))

		return nil
	}
}

// CmdZotStatus says whether zot runs here and answers, and what it holds.
func CmdZotStatus(fs *flag.FlagSet) cli.RunIn {
	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		if w.Context.Spec.Zot == nil {
			return errors.New("this cluster doesn't have a registry cache yet. You can run one here with thyra zot up, or on another host with thyra zot bundle")
		}

		addr := w.Context.Spec.Zot.Address
		ui.Say("The machines reach zot at %s", addr)

		if engine, err := imager.Engine(); err == nil {
			name := container(engine, w)

			state, err := exec.CommandContext(ctx, engine, "inspect", "-f", "{{.State.Status}}", name).Output()
			if err != nil {
				ui.Info("It isn't running on this computer")
			} else {
				ui.Info("It's on this computer, in the container %s (%s)", name, strings.TrimSpace(string(state)))
			}
		}

		adminPw, err := w.ReadSecret(filepath.Join(workspace.ZotDir, "admin-password"))
		if err != nil {
			return err
		}

		var catalog struct {
			Repositories []string `json:"repositories"`
		}

		status, err := AskZot(ctx, w, addr, "/v2/_catalog", zot.AdminUser, adminPw, &catalog)
		if err != nil || status != http.StatusOK {
			why := fmt.Sprintf("status %d", status)
			if err != nil {
				why = host.DialError(err)
			}

			ui.Warn("zot doesn't answer at %s (%s), so the machines pull straight from the registries", addr, why)
			ui.Hint("%s", ZotFix(w))

			return nil
		}

		ui.OK("zot answers at %s, and has %d %s", addr, len(catalog.Repositories), ui.Plural(len(catalog.Repositories), "repository", "repositories"))

		for _, r := range catalog.Repositories {
			ui.Info("%s", r)
		}

		return nil
	}
}

// CmdZotBundle writes a folder that runs zot on another host: the config, logins and
// certificate, and a compose.yaml.
func CmdZotBundle(fs *flag.FlagSet) cli.RunIn {
	address, upstreams := zotFlags(fs)

	return func(_ context.Context, w *workspace.Workspace, rest []string) error {
		if len(rest) != 1 {
			return cli.Missing("a folder, and where zot will run", "thyra zot bundle <folder> --address <host[:port]>")
		}

		// The address set before may be this computer's, from the zot that runs here.
		before := ""
		if w.Context.Spec.Zot != nil {
			before, _, _ = zot.SplitAddress(w.Context.Spec.Zot.Address)
		}

		if *address == "" && (before == "" || host.IsLocal(before)) {
			return errors.New("we need the address that the machines will reach zot at on that host, e.g. --address nas.example.com")
		}

		ui.Section("Registry cache for another host")

		c, err := ConfigureZot(w, *address, *upstreams)
		if err != nil {
			return err
		}

		c.Say()

		_, port, _ := zot.SplitAddress(c.Address)
		out := rest[0]

		if err := os.MkdirAll(filepath.Join(out, "data"), 0o700); err != nil {
			return err
		}

		// The folder has zot's logins and key, and may well be inside the repository.
		if err := os.WriteFile(filepath.Join(out, ".gitignore"), []byte("*\n"), 0o644); err != nil { //nolint:gosec // nothing secret
			return err
		}

		files, err := ZotFiles(w)
		if err != nil {
			return err
		}

		for f, data := range files {
			if err := workspace.WritePrivate(filepath.Join(out, f), data); err != nil {
				return err
			}
		}

		compose, err := zot.Compose(port)
		if err != nil {
			return err
		}

		if err := os.WriteFile(filepath.Join(out, "compose.yaml"), compose, 0o644); err != nil {
			return err
		}

		ui.Item(out+"/", "copy this folder to that host, and run "+ui.Code("docker compose up -d")+" (or podman compose) there")
		ui.Warn("It contains the logins and the certificate key for zot, so make sure to copy it over e.g. ssh, and to keep it to yourself")
		ui.Hint("Next, commit %s, and run thyra sync to make the machines use it", w.Path("common", MirrorsFile))

		return nil
	}
}
