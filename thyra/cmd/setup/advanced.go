package setup

import (
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// afterBoot are what thyra init --advanced only asks whether you want. The rest depends on a
// machine's hardware, so bootstrap asks it. Until then the file is there with only a comment.
var afterBoot = []struct{ file, about, question string }{
	{clusterdir.NetworksFile, "the networks", "Set up VLANs, bridges for VMs, or a storage network?"},
	{clusterdir.VolumesFile, "the partitions", "Set up partitions for your own data?"},
}

// askForLater asks whether you want those, with the default no.
func askForLater(p *ui.Prompter, w *workspace.Workspace, o *Options) error {
	titled := !p.Interactive() // nothing is asked then

	for _, x := range afterBoot {
		if !o.Advanced || clusterdir.Settled(w, x.file) {
			continue
		}

		if !titled {
			ui.Section("Networks and partitions")

			titled = true
		}

		want, err := p.YesNo(x.question+" (We go through the details during the bootstrap)", false)
		if err != nil {
			return err
		}

		if !want {
			continue
		}

		doc := "# thyra bootstrap asks about " + x.about + " once the first machine has booted, and writes them here.\n"
		if err := clusterdir.WriteDoc(w, x.file, []byte(doc), "we fill this in during the bootstrap"); err != nil {
			return err
		}
	}

	return nil
}
