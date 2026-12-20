package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// gitRepo runs the git command line in a checkout, so that commits are signed the way
// the user's own git signs them (an agent, a password manager, a hardware key).
type gitRepo struct{ dir string }

func (g gitRepo) run(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", g.dir}, args...)...)

	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}

		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}

	return strings.TrimSpace(stdout.String()), nil
}

// interactive runs git with the terminal attached, for what may ask for a passphrase or
// a touch (signing, pushing).
func (g gitRepo) interactive(args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", g.dir}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}

	return nil
}

func (g gitRepo) config(key string) string {
	v, _ := g.run("config", "--get", key)

	return v
}

// isCheckout reports whether dir is the top of a git checkout.
func (g gitRepo) isCheckout() bool {
	top, err := g.run("rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}

	a, _ := filepath.EvalSymlinks(top)
	b, _ := filepath.EvalSymlinks(g.dir)

	return a == b
}

// branch is the checked-out branch, also on a repository without commits.
func (g gitRepo) branch() string {
	b, _ := g.run("symbolic-ref", "--short", "HEAD")

	return b
}

func (g gitRepo) hasCommits() bool {
	_, err := g.run("rev-parse", "--verify", "-q", "HEAD")

	return err == nil
}

func (g gitRepo) branchExists(name string) bool {
	_, err := g.run("rev-parse", "--verify", "-q", "refs/heads/"+name)

	return err == nil
}

func (g gitRepo) remoteURL() string {
	u, _ := g.run("remote", "get-url", "origin")

	return u
}

// signingKey is the public half of the key git signs commits with here.
type signingKey struct {
	// format is git's gpg.format: ssh or openpgp.
	format string
	// ssh is the authorized_keys line of an SSH key.
	ssh string
	// pgp is the armored public key gpg exports for an OpenPGP key, and id what it was
	// exported by (user.signingkey, else user.email).
	pgp []byte
	id  string
}

// signingKey is the key git signs commits with, and why there is none.
func (g gitRepo) signingKey() (signingKey, error) {
	switch f := orDefault(g.config("gpg.format"), "openpgp"); f {
	case "ssh":
		key, err := g.sshSigningKey()

		return signingKey{format: f, ssh: key}, err
	case "openpgp":
		return g.pgpSigningKey()
	default:
		return signingKey{}, fmt.Errorf("git signs commits with %q, and Thyra checks SSH and OpenPGP signatures only: "+
			"git config gpg.format ssh && git config user.signingkey ~/.ssh/id_ed25519.pub, or gpg.format openpgp with a GnuPG key (README: Signing commits)", f)
	}
}

// pgpSigningKey exports the public key git signs with, from the gpg git runs: the key
// named by user.signingkey, else the one gpg finds for user.email, as git does.
func (g gitRepo) pgpSigningKey() (signingKey, error) {
	id := strings.TrimSuffix(g.config("user.signingkey"), "!")
	if id == "" {
		id = g.config("user.email")
	}

	if id == "" {
		return signingKey{}, errors.New("git has neither user.signingkey nor user.email: git config user.signingkey <your GnuPG key id>")
	}

	program := orDefault(g.config("gpg.openpgp.program"), orDefault(g.config("gpg.program"), "gpg"))

	var stderr bytes.Buffer

	cmd := exec.Command(program, "--batch", "--armor", "--export", id)
	cmd.Stderr = &stderr

	out, err := cmd.Output()
	if err != nil {
		return signingKey{}, fmt.Errorf("%s --export %s: %w: %s", program, id, err, strings.TrimSpace(stderr.String()))
	}

	if len(bytes.TrimSpace(out)) == 0 {
		return signingKey{}, fmt.Errorf("%s has no public key for %q: set git config user.signingkey to your key's id (gpg --list-secret-keys --keyid-format long)", program, id)
	}

	return signingKey{format: "openpgp", pgp: out, id: id}, nil
}

// sshSigningKey is the SSH public key git signs commits with.
func (g gitRepo) sshSigningKey() (string, error) {
	key := g.config("user.signingkey")

	switch {
	case key == "":
		return "", errors.New("git has no user.signingkey: git config user.signingkey ~/.ssh/id_ed25519.pub")
	case strings.HasPrefix(key, "key::"):
		return strings.TrimPrefix(key, "key::"), nil
	case strings.HasPrefix(key, "ssh-") || strings.HasPrefix(key, "ecdsa-") || strings.HasPrefix(key, "sk-"):
		return key, nil
	}

	path := key
	if strings.HasPrefix(path, "~/") {
		home, _ := os.UserHomeDir()
		path = filepath.Join(home, path[2:])
	}

	if !strings.HasSuffix(path, ".pub") {
		if _, err := os.Stat(path + ".pub"); err == nil {
			path += ".pub"
		} else {
			out, err := exec.Command("ssh-keygen", "-y", "-f", path).Output()
			if err != nil {
				return "", fmt.Errorf("the public half of user.signingkey %s: %w", key, err)
			}

			return strings.TrimSpace(string(out)), nil
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("user.signingkey: %w", err)
	}

	return strings.TrimSpace(string(data)), nil
}

// staged reports whether the index differs from HEAD.
func (g gitRepo) staged() bool {
	_, err := g.run("diff", "--cached", "--quiet")

	return err != nil
}

// commit stages paths and makes a signed commit of them, if anything changed. It reports
// whether it committed.
func (g gitRepo) commit(message string, paths ...string) (bool, error) {
	if _, err := g.run(append([]string{"add", "-A", "--"}, paths...)...); err != nil {
		return false, err
	}

	if g.hasCommits() && !g.staged() {
		return false, nil
	}

	if err := g.interactive("commit", "-q", "-S", "-m", message); err != nil {
		return false, err
	}

	return true, nil
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}

	return s
}
