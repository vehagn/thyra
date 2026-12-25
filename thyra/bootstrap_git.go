package main

import (
	"fmt"
	"strings"

	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
)

// commitMessage is a message for a commit in conventional commits style, with the cluster as
// its scope.
func commitMessage(inv *render.Inventory, kind, what string) string {
	return fmt.Sprintf("%s(%s): %s", kind, inv.Cluster.Name, what)
}

// listed is names in a commit message: "a, b and c", or how many of what where that gets long.
func listed(names []string, what string) string {
	switch last := len(names) - 1; {
	case last == 0:
		return names[0]
	case last > 4:
		return fmt.Sprintf("%d %s", len(names), what)
	default:
		return strings.Join(names[:last], ", ") + " and " + names[last]
	}
}

// commitCluster commits what init wrote and you changed: everything but new machines.
func (b *bootstrapper) commitCluster() error {
	kind, does := "feat", "add"
	if b.g.committed(b.w.Path() + "/" + render.ClusterFile) {
		kind, does = "chore", "update"
	}

	return b.commitAndPush(commitMessage(b.inv, kind, does+" the cluster's config"))
}

// commitAndPush commits what changed in paths, or else in the cluster's folders, and pushes
// it. It shows what the commit holds first and, on a terminal without --yes, asks for its
// message: Enter takes the one given here.
func (b *bootstrapper) commitAndPush(message string, paths ...string) error {
	list, err := listMachines(b.w)
	if err != nil {
		return err
	}

	if len(paths) > 0 && list != "" {
		paths = append(paths, list)
	}

	if len(paths) == 0 {
		paths = []string{b.w.Path(), ".gitignore"}

		// One that is gone, too: thyra init may have started over without it.
		added := []string{scaffold.BootstrapPath(b.w.Path()), "clusters"}

		synced := flux.SyncPath(b.w)
		if synced != "" && !strings.HasPrefix(synced, "clusters/") {
			added = append(added, synced)
		}

		for _, m := range newModules(b.o) {
			added = append(added, scaffold.InfrastructurePath(synced, m.Name))
		}

		for _, f := range added {
			if b.g.has(f) {
				paths = append(paths, f)
			}
		}
	}

	if err := b.g.ignoresKeys(); err != nil {
		return err
	}

	files, err := b.g.stage(paths...)
	if err != nil {
		return err
	}

	push := !b.o.noPush && b.g.remoteURL() != ""

	if len(files) > 0 {
		if message, err = b.previewCommit(message, files); err != nil {
			return err
		}

		if message == "" {
			return fmt.Errorf("stopped, and nothing is committed. The changes are still staged (you can undo that with git restore --staged %s). Run %s again to commit them",
				strings.Join(paths, " "), b.again())
		}

		if err := b.g.commitStaged(message, files...); err != nil {
			return fmt.Errorf("%w. Once that's fixed, run %s again to continue", err, b.again())
		}

		okf("Committed: %s", ui.style(styleBold, message))
	}

	if !push {
		return nil
	}

	if ahead, _ := b.g.run("rev-list", "--count", "@{upstream}..HEAD"); ahead == "0" {
		return nil
	}

	// Thyra here reads this checkout, so the machines need no push. So we only ask once: after the
	// last commit, or when something pulls from origin.
	if b.p.interactive() {
		if b.moreCommits() {
			return nil
		}

		if who, err := b.pulls(); err != nil {
			return err
		} else if who != "" {
			hintf("%s pulls from origin, so we'll ask you to push before we start it", who)

			return nil
		}

		hintf("Thyra reads the local repository, so you don't have to push for the machines' sake")

		ok, err := b.p.yesNo("Push "+b.w.Branch()+" to origin?", false)
		if err != nil || !ok {
			return err
		}
	}

	return b.pushBranch()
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

	for _, m := range installed(b.w) {
		if m.Ready != nil {
			return m.Title, nil
		}
	}

	return "", nil
}

// pushBranch pushes the branch Thyra follows to origin.
func (b *bootstrapper) pushBranch() error {
	infof("git push origin %s", b.w.Branch())

	if err := b.g.push(b.w.Branch()); err != nil {
		return fmt.Errorf("%w. Once that's fixed, run %s again to continue", err, b.again())
	}

	okf("Pushed %s", ui.style(styleBold, b.w.Branch()))

	return nil
}

// canPull reports whether origin has the commit checked out here, which who pulls, e.g. the Flux
// that bootstrap/ starts. When it hasn't, it offers to push (--yes pushes, --no-push doesn't).
// False leaves who for a later thyra bootstrap.
func (b *bootstrapper) canPull(who string) (bool, error) {
	branch := b.w.Branch()

	if b.g.remoteURL() == "" {
		warnf("We haven't started %s yet, since it needs a remote to pull this repository from.", who)
		warnf("Add origin, push %s, and run thyra bootstrap again", branch)

		return false, nil
	}

	if b.g.pushed(branch) {
		return true, nil
	}

	push := !b.o.noPush

	if push && b.p.interactive() {
		var err error
		if push, err = b.p.yesNo("Push "+branch+" to origin now? ("+who+" needs the commit there)", true); err != nil {
			return false, err
		}
	}

	if !push {
		warnf("We haven't started %s yet. Push %s, and run thyra bootstrap again", who, branch)

		return false, nil
	}

	return true, b.pushBranch()
}

// previewCommit shows what the commit would hold and asks for its message, def unless another
// is typed: d shows the whole diff and asks again, and n makes no commit, which is an empty
// message. With --yes, or not on a terminal, it only shows.
func (b *bootstrapper) previewCommit(def string, files []string) (string, error) {
	summary, err := b.g.stagedSummary(files...)
	if err != nil {
		return "", err
	}

	section("Commit on branch %s", b.w.Branch())

	// git indents each line by one space; run trims the first one's.
	for _, l := range strings.Split(summary, "\n") {
		say("     %s", strings.TrimPrefix(l, " "))
	}

	if b.p.interactive() {
		hintf("Press Enter to use the message in brackets, or type your own")
	}

	for {
		answer, err := b.p.ask("Commit message (d: show the diff, n: stop)", def)
		if err != nil {
			return "", err
		}

		switch strings.ToLower(answer) {
		case "y", "yes":
			return def, nil
		case "n", "no":
			return "", nil
		case "d", "diff":
			if err := b.g.showStaged(files...); err != nil {
				return "", err
			}
		default:
			return answer, nil
		}
	}
}
