package images

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/internal/schematic"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// defaultFactory is Sidero's Image Factory.
const defaultFactory = "https://factory.talos.dev"

// FactoryURL is the Image Factory that we register schematics with: the one in TALOS_FACTORY_URL,
// or else Sidero's.
func FactoryURL() string {
	return cmp.Or(os.Getenv("TALOS_FACTORY_URL"), defaultFactory)
}

// CmdTalosKeys makes the Secure Boot signing keys, once.
func CmdTalosKeys(fs *flag.FlagSet) cli.RunIn {
	cn := fs.String("common-name", "Talos Secure Boot", "the signing certificate's common name")
	out := fs.String("out", "", "folder for the keys (default: .thyra/secureboot)")

	return func(_ context.Context, w *workspace.Workspace, _ []string) error {
		if *out == "" {
			*out = w.File(workspace.SecureBootDir)
		}

		if err := keys.SecureBootKeys(*out, *cn); err != nil {
			return err
		}

		ui.Item(*out+"/", "uki-signing-key.pem, uki-signing-cert.pem, pcr-signing-key.pem")
		ui.Warn("Make sure to back these up. A machine with these keys in its firmware won't boot anything else, and you need them to unlock disks that are sealed with its TPM")

		return nil
	}
}

// CmdSchematic prints the Cluster's schematic, its ID, or registers it with the Image
// Factory so that the Factory serves its installer.
func CmdSchematic(fs *flag.FlagSet) cli.RunIn {
	id := fs.Bool("id", false, "print the schematic's ID")
	register := fs.Bool("register", false, "register it with the Image Factory (--factory), so that it builds the installer")
	factory := fs.String("factory", FactoryURL(), "the Image Factory (TALOS_FACTORY_URL)")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		sid, err := inv.Spec.Talos.SchematicID()
		if err != nil {
			return err
		}

		if *register {
			// HeimdallOS has no Image Factory: one of your own still takes --factory.
			if d := distro.MustGet(inv.Spec.Talos.Distribution); !d.HasFactory() && *factory == defaultFactory {
				return fmt.Errorf("%s doesn't have an Image Factory. The machines install from spec.talos.installer instead, "+
					"which you can build with thyra talos installer. If you run your own Factory, you can point to it with --factory", d.Title)
			}

			targets, err := InstallerTargets(inv)
			if err != nil {
				return err
			}

			for _, t := range targets {
				if err := t.Register(ctx, *factory); err != nil {
					return err
				}
			}

			return nil
		}

		if *id {
			fmt.Println(sid)

			return nil
		}

		data, err := inv.Spec.Talos.Schematic.Marshal()
		if err != nil {
			return err
		}

		_, err = os.Stdout.Write(data)

		return err
	}
}

// registerSchematic posts the schematic to an Image Factory and returns the ID it gives.
func registerSchematic(ctx context.Context, factory string, s *schematic.Schematic) (string, error) {
	data, err := s.Marshal()
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(factory, "/")+"/schematics", bytes.NewReader(data))
	if err != nil {
		return "", err
	}

	resp, err := (&http.Client{Timeout: time.Minute}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("the Image Factory: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}

	var answer struct {
		ID string `json:"id"`
	}

	if err := json.Unmarshal(body, &answer); err != nil {
		return "", fmt.Errorf("the Image Factory's answer: %w", err)
	}

	return answer.ID, nil
}

// CmdInstaller builds the installer image from installer-base and the schematic, signed
// with our keys when the Cluster has secureBoot, and pushes it.
func CmdInstaller(fs *flag.FlagSet) cli.RunIn {
	pushTo := fs.String("push-to", os.Getenv("TALOS_REGISTRY"), "repository to push to, when you reach it at another name than the machines do (TALOS_REGISTRY; default spec.talos.installer)")
	missing := fs.Bool("missing", false, "only build the installers that aren't in the registry yet")
	machine := fs.String("machine", "", "only build the installer for this machine (default: the ones for all machines)")
	binary := fs.String("imager", "", "run this Talos imager instead of the one in a container. It's for when we're already in the imager's own container, as in the builds in the cluster (thyra talos cluster-builds)")

	return func(ctx context.Context, w *workspace.Workspace, _ []string) error {
		// The machines' own extensions matter here, but not the documents in their classes.
		inv, err := render.LoadMachines(w.ClusterDir())
		if err != nil {
			return err
		}

		return EnsureInstallers(ctx, w, inv, InstallerOptions{pushTo: *pushTo, rebuild: !*missing, only: *machine, imager: *binary})
	}
}

// Register registers the target's schematic with an Image Factory, which then serves its
// installer. A vanilla schematic needs no registering.
func (t InstallerTarget) Register(ctx context.Context, factory string) error {
	c := t.schematic.Customization
	if len(c.SystemExtensions.OfficialExtensions) == 0 && len(c.ExtraKernelArgs) == 0 {
		return nil
	}

	got, err := registerSchematic(ctx, factory, &t.schematic)
	if err != nil {
		return fmt.Errorf("couldn't register %s installer with the Image Factory (%w)", t.whose(), err)
	}

	if got != t.id {
		return fmt.Errorf("the Image Factory says that %s schematic is %s, but we expected %s", t.whose(), got, t.id)
	}

	ui.OK("The Image Factory builds %s installer, %s", t.whose(), ui.Style(ui.Bold, t.ref))

	return nil
}
