package main

import (
	"os"
	"path/filepath"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// afterBoot are what thyra init --advanced only asks whether you want. The rest depends on a
// machine's hardware, so bootstrap asks it. Until then the file is there with only a comment.
var afterBoot = []struct{ file, about, question string }{
	{networksFile, "the networks", "Set up VLANs, bridges for VMs, or a storage network?"},
	{volumesFile, "the partitions", "Set up partitions for your own data?"},
}

// settled reports whether a file in the cluster's folder is there, with more than that comment.
func settled(w *workspace.Workspace, file string) bool {
	data, err := os.ReadFile(filepath.Join(w.ClusterDir(), file))

	return err == nil && !render.OnlyComments(data)
}

// askForLater asks whether you want those, with the default no.
func askForLater(p *prompter, w *workspace.Workspace, o *bootstrapOptions) error {
	titled := !p.interactive() // nothing is asked then

	for _, x := range afterBoot {
		if !o.advanced || settled(w, x.file) {
			continue
		}

		if !titled {
			section("Networks and partitions")

			titled = true
		}

		want, err := p.yesNo(x.question+" (We go through the details during the bootstrap)", false)
		if err != nil {
			return err
		}

		if !want {
			continue
		}

		item(filepath.Join(w.Path(), x.file), "we fill this in during the bootstrap")

		if err := os.WriteFile(filepath.Join(w.ClusterDir(), x.file),
			[]byte("# thyra bootstrap asks about "+x.about+" once the first machine has booted, and writes them here.\n"), 0o644); err != nil {
			return err
		}
	}

	return nil
}
