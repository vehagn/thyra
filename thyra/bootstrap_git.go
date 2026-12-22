package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/vehagn/thyra/thyra/scaffold"
)

// commitAndPush commits the cluster's folders and pushes them. It shows what
// the commit holds first and, on a terminal without --yes, asks.
func (b *bootstrapper) commitAndPush(message string) error {
	paths := []string{b.w.Path(), ".gitignore"}

	for _, f := range []string{scaffold.BootstrapPath, "clusters", scaffold.TupprPath} {
		if _, err := os.Stat(filepath.Join(b.w.Root, f)); err == nil {
			paths = append(paths, f)
		}
	}

	changed, err := b.g.stage(paths...)
	if err != nil {
		return err
	}

	push := !b.o.noPush && b.g.remoteURL() != ""

	if changed {
		ok, err := b.previewCommit(message, paths)
		if err != nil {
			return err
		}

		if !ok {
			return fmt.Errorf("stopped before committing: the changes stay staged (git diff --cached; git restore --staged %s undoes that). "+
				"Run thyra bootstrap again to commit them", strings.Join(paths, " "))
		}

		if err := b.g.commitStaged(message); err != nil {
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

		if hasFlux(b.w) {
			hintf("Flux pulls from origin: before it starts, thyra bootstrap asks again if it has to")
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
func (b *bootstrapper) previewCommit(message string, paths []string) (bool, error) {
	summary, err := b.g.stagedSummary(paths...)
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

	question := "Commit it? (d: show the diff)"

	for {
		fmt.Fprint(b.p.out, promptLine(question, "Y/n/d"))

		line, err := b.p.readLine()
		if err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}

		switch strings.ToLower(strings.TrimSpace(line)) {
		case "", "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		case "d", "diff":
			if err := b.g.showStaged(paths...); err != nil {
				return false, err
			}
		}

		if errors.Is(err, io.EOF) {
			return false, nil
		}
	}
}
