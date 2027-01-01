package bootstrap

import (
	"fmt"
	"strings"

	"github.com/vehagn/thyra/thyra/cmd/images"
	"github.com/vehagn/thyra/thyra/cmd/setup"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
)

// commitCluster commits what init wrote and you changed: everything but new machines.
func (b *bootstrapper) commitCluster() error {
	kind, does := "feat", "add"
	if b.g.Committed(clusterdir.ClusterFile(b.w)) {
		kind, does = "chore", "update"
	}

	return b.commitAndPush(git.CommitMessage(b.inv.Cluster.Name, kind, does+" the cluster's config"))
}

// commitAndPush commits what changed in paths, or else in the cluster's folders, and pushes
// it. It shows what the commit holds first and, on a terminal without --yes, asks for its
// message: Enter takes the one given here.
func (b *bootstrapper) commitAndPush(message string, paths ...string) error {
	list, err := images.WriteMachineList(b.w)
	if err != nil {
		return err
	}

	if len(paths) == 0 {
		paths = b.clusterPaths()
	} else if list != "" {
		paths = append(paths, list)
	}

	if err := b.commit(message, paths); err != nil {
		return err
	}

	if b.o.NoPush || b.g.RemoteURL() == "" {
		return nil
	}

	if ahead, _ := b.g.Run("rev-list", "--count", "@{upstream}..HEAD"); ahead == "0" {
		return nil
	}

	if b.p.Interactive() {
		if ok, err := b.wantsPush(); err != nil || !ok {
			return err
		}
	}

	return b.pushBranch()
}

// clusterPaths are all the files and folders in the repository that Thyra writes to.
func (b *bootstrapper) clusterPaths() []string {
	paths := []string{b.w.Path(), clusterdir.ClusterFile(b.w), ".gitignore"}

	// These may not be there. One that is gone counts too: thyra init may have started over without it.
	maybe := []string{scaffold.BootstrapPath(b.w.Path()), "clusters"}

	synced := flux.SyncPath(b.w)
	if synced != "" && !strings.HasPrefix(synced, "clusters/") {
		maybe = append(maybe, synced)
	}

	for _, m := range setup.NewModules(&b.o.Options) {
		maybe = append(maybe, scaffold.InfrastructurePath(synced, m.Name))
	}

	for _, f := range maybe {
		if b.g.Has(f) {
			paths = append(paths, f)
		}
	}

	return paths
}

// commit commits what changed in paths, if anything did.
func (b *bootstrapper) commit(message string, paths []string) error {
	if err := b.g.IgnoresKeys(); err != nil {
		return err
	}

	files, err := b.g.Stage(paths...)
	if err != nil || len(files) == 0 {
		return err
	}

	if message, err = b.previewCommit(message, files); err != nil {
		return err
	}

	if message == "" {
		return fmt.Errorf("stopped, and nothing is committed. The changes are still staged (you can undo that with git restore --staged %s). Run %s again to commit them",
			strings.Join(paths, " "), b.again())
	}

	if err := b.g.CommitStaged(message, files...); err != nil {
		return fmt.Errorf("%w. Once that's fixed, run %s again to continue", err, b.again())
	}

	ui.OK("Committed: %s", ui.Style(ui.Bold, message))

	return nil
}

// wantsPush asks whether to push now. Thyra here reads this checkout, so the machines need no push. So we
// only ask once: after the last commit, or when something pulls from origin.
func (b *bootstrapper) wantsPush() (bool, error) {
	if b.moreCommits() {
		return false, nil
	}

	if who, err := b.pulls(); err != nil {
		return false, err
	} else if who != "" {
		ui.Hint("%s pulls from origin, so we'll ask you to push before we start it", who)

		return false, nil
	}

	ui.Hint("Thyra reads the local repository, so you don't have to push for the machines' sake")

	return b.p.YesNo("Push "+b.w.Branch()+" to origin?", false)
}

// moreCommits reports whether this run still has machines to write to git.
func (b *bootstrapper) moreCommits() bool {
	return b.cmd == bootstrapCommand && !b.written && len(b.roles)+len(b.back)+len(b.waiting) > 0
}

// pulls names the module that this run starts, and that pulls the repository from origin.
func (b *bootstrapper) pulls() (string, error) {
	if b.cmd != bootstrapCommand {
		return "", nil
	}

	// A cluster that runs has started it before.
	if known, err := b.known(); err != nil || len(known) > 0 {
		return "", err
	}

	for _, m := range setup.Installed(b.w) {
		if m.Ready != nil {
			return m.Title, nil
		}
	}

	return "", nil
}

// pushBranch pushes the branch Thyra follows to origin.
func (b *bootstrapper) pushBranch() error {
	ui.Info("git push origin %s", b.w.Branch())

	if err := b.g.Push(b.w.Branch()); err != nil {
		return fmt.Errorf("%w. Once that's fixed, run %s again to continue", err, b.again())
	}

	ui.OK("Pushed %s", ui.Style(ui.Bold, b.w.Branch()))

	return nil
}

// canPull reports whether origin has the commit checked out here, which who pulls, e.g. the Flux
// that bootstrap/ starts. When it hasn't, it offers to push (--yes pushes, --no-push doesn't).
// False leaves who for a later thyra bootstrap.
func (b *bootstrapper) canPull(who string) (bool, error) {
	branch := b.w.Branch()

	if b.g.RemoteURL() == "" {
		ui.Warn("We haven't started %s yet, since it needs a remote to pull this repository from.", who)
		ui.Warn("Add origin, push %s, and run thyra bootstrap again", branch)

		return false, nil
	}

	if b.g.Pushed(branch) {
		return true, nil
	}

	push := !b.o.NoPush

	if push && b.p.Interactive() {
		var err error
		if push, err = b.p.YesNo("Push "+branch+" to origin now? ("+who+" needs the commit there)", true); err != nil {
			return false, err
		}
	}

	if !push {
		ui.Warn("We haven't started %s yet. Push %s, and run thyra bootstrap again", who, branch)

		return false, nil
	}

	return true, b.pushBranch()
}

// previewCommit shows what the commit would hold and asks for its message, def unless another
// is typed: d shows the whole diff and asks again, and n makes no commit, which is an empty
// message. With --yes, or not on a terminal, it only shows.
func (b *bootstrapper) previewCommit(def string, files []string) (string, error) {
	summary, err := b.g.StagedSummary(files...)
	if err != nil {
		return "", err
	}

	ui.Section("Commit on branch %s", b.w.Branch())

	// git indents each line by one space; run trims the first one's.
	for _, l := range strings.Split(summary, "\n") {
		ui.Say("     %s", strings.TrimPrefix(l, " "))
	}

	if b.p.Interactive() {
		ui.Hint("Press Enter to use the message in brackets, or type your own")
	}

	for {
		answer, err := b.p.Ask("Commit message (d: show the diff, n: stop)", def)
		if err != nil {
			return "", err
		}

		switch strings.ToLower(answer) {
		case "y", "yes":
			return def, nil
		case "n", "no":
			return "", nil
		case "d", "diff":
			if err := b.g.ShowStaged(files...); err != nil {
				return "", err
			}
		default:
			return answer, nil
		}
	}
}
