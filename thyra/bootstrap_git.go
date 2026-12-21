package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/source"
)

// signing makes sure git signs commits with an SSH or OpenPGP key, and that Thyra
// trusts it.
func (b *bootstrapper) signing() error {
	section("Signing")
	hintf("Thyra acts only on commits signed by a key in your allowed_signers or allowed_pgp_keys.asc")

	key, err := b.g.signingKey()
	if err != nil {
		return err
	}

	if key.format == "openpgp" {
		return b.trustPGP(key)
	}

	return b.trustSSH(key.ssh)
}

func (b *bootstrapper) trustSSH(key string) error {
	file := env("THYRA_ALLOWED_SIGNERS", allowedSignersDefault())

	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(key))
	if err != nil {
		return fmt.Errorf("your signing key %q: %w", truncate(key, 40), err)
	}

	if signers, err := source.LoadSigners(file); err == nil {
		for _, s := range signers {
			if s.Key != nil && bytes.Equal(s.Key.Marshal(), pub.Marshal()) {
				okf("%s trusts your signing key", file)
				os.Setenv("THYRA_ALLOWED_SIGNERS", file)

				return nil
			}
		}
	}

	key = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))

	email := orDefault(b.g.config("user.email"), "you")
	line := fmt.Sprintf("%s namespaces=\"git\" %s\n", email, key)

	if ok, err := b.p.confirm(fmt.Sprintf("Add your signing key (%s) to %s?", truncate(key, 40), file)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("add your SSH signing key to %s first: %s", file, strings.TrimSpace(line))
	}

	if err := appendPrivate(file, []byte(line)); err != nil {
		return err
	}

	os.Setenv("THYRA_ALLOWED_SIGNERS", file)
	okf("added to %s: Thyra trusts commits signed with it", file)

	return nil
}

// trustPGP is trustSSH for a GnuPG key: the file holds armored public keys, and the key
// counts as there when every key gpg exported for it is, by fingerprint.
func (b *bootstrapper) trustPGP(key signingKey) error {
	file := env("THYRA_ALLOWED_PGP_KEYS", allowedPGPKeysDefault())

	mine, err := source.ParsePGPKeys(key.pgp)
	if err != nil {
		return fmt.Errorf("your OpenPGP key %s: %w", key.id, err)
	}

	fingerprints := make([]string, len(mine))
	for i, e := range mine {
		fingerprints[i] = fmt.Sprintf("%X", e.PrimaryKey.Fingerprint)
	}

	if trusted, err := source.LoadPGPKeys(file); err == nil {
		have := map[string]bool{}
		for _, e := range trusted {
			have[fmt.Sprintf("%X", e.PrimaryKey.Fingerprint)] = true
		}

		all := true
		for _, f := range fingerprints {
			all = all && have[f]
		}

		if all {
			okf("%s trusts your OpenPGP key", file)
			os.Setenv("THYRA_ALLOWED_PGP_KEYS", file)

			return nil
		}
	}

	what := "key " + strings.Join(fingerprints, ", ")
	if len(fingerprints) > 1 {
		what = fmt.Sprintf("%d keys gpg has for %s (%s)", len(fingerprints), key.id, strings.Join(fingerprints, ", "))
	}

	if ok, err := b.p.confirm(fmt.Sprintf("Add your OpenPGP %s to %s?", what, file)); err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("add your OpenPGP key to %s first: gpg --armor --export %s >> %s", file, key.id, file)
	}

	if err := appendPrivate(file, key.pgp); err != nil {
		return err
	}

	os.Setenv("THYRA_ALLOWED_PGP_KEYS", file)
	okf("added to %s: Thyra trusts commits signed with it", file)

	return nil
}

// appendPrivate appends data to a file only you can read, making it and its folder.
func appendPrivate(file string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}

	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}

	if _, err := f.Write(data); err != nil {
		f.Close()

		return err
	}

	return f.Close()
}

// commitAndPush commits the cluster's folders, signed, and pushes them. It shows what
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

		okf("signed commit: %s", ui.style(styleBold, message))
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

	question := "Commit it, signed? (d: show the diff)"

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
