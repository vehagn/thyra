package setup

import (
	"fmt"
	"path"

	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/distro"
	"github.com/vehagn/thyra/thyra/keys"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/workspace"
)

// zotModule is the module for the registry cache. It's here, and not beside the others, since the
// installer that we build may go there too, and thyra zot does the rest of the work.
func zotModule(o *Options) *modules.Module {
	return &modules.Module{
		Name: "zot", Title: "zot", Stage: modules.Images,
		Flags: func(fs *flag.FlagSet) {
			fs.StringVar(&o.zot, "zot", o.zot, "a registry cache (zot) that the machines pull every image through, either here (thyra bootstrap runs it on this machine) or the host[:port] that will run it (see thyra zot bundle). Without it, the machines pull straight from the registries")
		},
		Ask: func(ui modules.UI, c *modules.Cluster, again bool) (bool, error) {
			if c.Workspace.Context.Spec.Zot != nil { // it's in .thyra/ already
				return true, nil
			}

			def := "none"

			switch {
			case again && o.zot == "here":
				def = "here"
			case again && o.zot != "":
				def = "elsewhere"
			case !again && c.OwnInstaller && !o.given["installer"]:
				def = "here"

				if !ui.Interactive() {
					why := "Secure Boot needs an installer signed with your keys"
					if d := distro.MustGet(o.distribution); !d.HasFactory() {
						why = d.Title + " has no Image Factory"
					}

					ui.Info("%s, so we build the installer and keep it in a registry cache (zot) on this machine. Use --installer to pick another registry", why)
				}
			}

			if ui.Interactive() {
				ui.Hint("A registry cache (zot) keeps a copy of every image, so the machines only download each one once.")
				ui.Hint("If it's down, they pull straight from the registries")

				if c.OwnInstaller {
					ui.Hint("It also holds the installer we build, so that you don't need an account at a registry")
				}
			}

			where, err := ui.Choose("Where should the registry cache run?", []modules.Option{
				{Name: "here", About: "on this machine, with podman or docker. We start it during the bootstrap"},
				{Name: "elsewhere", About: "on another host, e.g. a NAS. thyra zot bundle makes a folder with all it needs there"},
				{Name: "none", About: "no cache"},
			}, def)
			if err != nil {
				return false, err
			}

			before := o.zot

			switch where {
			case "here":
				o.zot = "here"
			case "none":
				o.zot = ""
			default:
				if before == "here" {
					before = ""
				}

				if o.zot, err = ui.Ask("Which host should it run on? (host or host:port)", before, checkZotAddress); err != nil {
					return false, err
				}
			}

			return o.zot != "", nil
		},
		Setup: func(_ modules.UI, _ *modules.Cluster) error {
			if o.zot == "" {
				return nil
			}

			if err := checkZotAddress(o.zot); err != nil {
				return fmt.Errorf("--zot: %w", err)
			}

			return nil
		},
		Summary: func(c *modules.Cluster) string {
			s := zotAddress(c.Workspace, o)
			if o.zot == "here" {
				s += ", on this machine"
			}

			return s
		},
		Here: func(w *workspace.Workspace) (string, bool) {
			if w.Context.Spec.Zot == nil {
				return "", false
			}

			return w.Context.Spec.Zot.Address, true
		},
		Written: func(c *modules.Cluster) ([]string, error) { return writeZot(c.Workspace, o) },
	}
}

// writeZot sets up a new zot, or the one .thyra/ has already, whose mirrors the new cluster needs.
func writeZot(w *workspace.Workspace, o *Options) ([]string, error) {
	// zot's certificate comes from the private CA: make it first with the key type
	// asked for, or zot's would make it with the default.
	if err := keys.EnsureCA(w.File(workspace.CADir), keys.KeyType(o.keyType)); err != nil {
		return nil, err
	}

	address := zotAddress(w, o)
	if w.Context.Spec.Zot != nil {
		address = ""
	}

	if _, err := registry.ConfigureZotQuietly(w, address); err != nil {
		return nil, err
	}

	return []string{path.Join(w.Path(), "common", registry.MirrorsFile)}, nil
}
