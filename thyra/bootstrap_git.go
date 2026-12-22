package main

import (
	"fmt"
	"strings"

	"github.com/vehagn/thyra/thyra/scaffold"
)

// commitAndPush commits what changed in paths, or else in the cluster's folders, and pushes
// it; what says what this run did. It shows what the commit holds first and, on a terminal
// without --yes, asks.
func (b *bootstrapper) commitAndPush(what string, paths ...string) error {
	message := b.cmd + ": " + what

	if len(paths) == 0 {
		paths = []string{b.w.Path(), ".gitignore"}

		// One that is gone, too: thyra init may have started over without it.
		for _, f := range []string{scaffold.BootstrapPath, "clusters", scaffold.TupprPath} {
			if b.g.has(f) {
				paths = append(paths, f)
			}
		}
	}

	files, err := b.g.stage(paths...)
	if err != nil {
		return err
	}

	push := !b.o.noPush && b.g.remoteURL() != ""

	if len(files) > 0 {
		ok, err := b.previewCommit(message, files)
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("stopped before committing: the changes stay staged (git diff --cached; git restore --staged %s undoes that). "+
				"%s again commits them", strings.Join(paths, " "), b.again())
		}

		if err := b.g.commitStaged(message, files...); err != nil {
			return err
		}

		okf("committed: %s", ui.style(styleBold, message))
	}

	if !push {
		return nil
	}

	if ahead, _ := b.g.run("rev-list", "--count", "@{upstream}..HEAD"); ahead == "0" {
		return nil
	}

	// Thyra here reads this checkout, so the machines need no push. Flux pulls from
	// origin: before it starts, fluxCanPull asks again if the commit isn't there yet.
	if b.p.interactive() {
		hintf("Thyra here reads this checkout, so the machines need no push")

		if b.cmd == bootstrapCommand && hasFlux(b.w) {
			hintf("Flux pulls from origin: before it starts, %s asks again if it has to", b.cmd)
		}

		ok, err := b.p.yesNo("Push "+b.w.Branch()+" to origin now?", false)
		if err != nil || !ok {
			return err
		}
	}

	return b.pushBranch()
}

// pushBranch pushes the branch Thyra follows to origin.
func (b *bootstrapper) pushBranch() error {
	infof("git push origin %s", b.w.Branch())

	if err := b.g.push(b.w.Branch()); err != nil {
		return err
	}

	okf("pushed to %s: Thyra follows this branch as it is, no pull request needed", ui.style(styleBold, b.w.Branch()))

	return nil
}

// fluxCanPull reports whether origin has the commit checked out here, which the Flux
// that bootstrap/ starts pulls. When it hasn't, it offers to push (--yes pushes,
// --no-push doesn't); false leaves Flux for a later thyra bootstrap.
func (b *bootstrapper) fluxCanPull() (bool, error) {
	branch := b.w.Branch()

	if b.g.remoteURL() == "" {
		warnf("Flux pulls the repository from a remote, and there is none: add origin, push %s,", branch)
		warnf("then run thyra bootstrap again to start Flux")

		return false, nil
	}

	if b.g.pushed(branch) {
		return true, nil
	}

	push := !b.o.noPush

	if push && b.p.interactive() {
		var err error
		if push, err = b.p.yesNo("Flux pulls from origin, which hasn't got this commit yet. Push "+branch+" now?", true); err != nil {
			return false, err
		}
	}

	if !push {
		warnf("Flux waits: push %s, then run thyra bootstrap again to start it", branch)

		return false, nil
	}

	return true, b.pushBranch()
}

// previewCommit shows what the commit would hold and asks whether to make it: d shows
// the whole diff, then asks again. With --yes, or not on a terminal, it only shows.
func (b *bootstrapper) previewCommit(message string, files []string) (bool, error) {
	summary, err := b.g.stagedSummary(files...)
	if err != nil {
		return false, err
	}

	infof("the commit %s, on branch %s:", ui.style(styleBold, message), ui.style(styleBold, b.w.Branch()))

	// git indents each line by one space; run trims the first one's.
	for _, l := range strings.Split(summary, "\n") {
		say("       %s", strings.TrimPrefix(l, " "))
	}

	if !b.p.interactive() {
		return true, nil
	}

	for {
		answer, err := b.p.letter("Commit it? (d: show the diff)", "Y/n/d")
		if err != nil || answer != "d" {
			return answer == "y", err
		}

		if err := b.g.showStaged(files...); err != nil {
			return false, err
		}
	}
}
