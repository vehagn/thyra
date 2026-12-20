package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestBootstrapTrustsGPGKey: git signing with GnuPG (gpg.format openpgp, the default).
// bootstrap exports the key from gpg, adds it to allowed_pgp_keys.asc once, and a commit
// the real git signs with it is trusted.
func TestBootstrapTrustsGPGKey(t *testing.T) {
	if _, err := exec.LookPath("gpg"); err != nil {
		t.Skip("no gpg")
	}

	t.Run("ed25519", func(t *testing.T) { testGPGKey(t, false, "sha1") })
	// A certify-only primary key with an RSA signing subkey, which git names by the
	// subkey's id with a "!".
	t.Run("rsa subkey", func(t *testing.T) { testGPGKey(t, true, "sha1") })
	t.Run("sha256 repository", func(t *testing.T) { testGPGKey(t, false, "sha256") })
}

func testGPGKey(t *testing.T, subkey bool, objectFormat string) {
	home := t.TempDir()
	gnupg := filepath.Join(home, "gnupg")
	if err := os.Mkdir(gnupg, 0o700); err != nil {
		t.Fatal(err)
	}

	isolateGit(t)
	t.Setenv("GNUPGHOME", gnupg)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("THYRA_ALLOWED_PGP_KEYS", "")
	t.Setenv("THYRA_ALLOWED_SIGNERS", "")

	t.Cleanup(func() { exec.Command("gpgconf", "--kill", "gpg-agent").Run() })

	run := func(name string, args ...string) string {
		t.Helper()

		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}

		return string(out)
	}

	signingKey := ""

	if subkey {
		run("gpg", "--batch", "--passphrase", "", "--quick-generate-key", "Dev <dev@example.com>", "rsa3072", "cert", "never")
		fpr := gpgField(run("gpg", "--with-colons", "--list-keys", "dev@example.com"), "fpr", 9)
		run("gpg", "--batch", "--passphrase", "", "--quick-add-key", fpr, "rsa3072", "sign", "never")
		signingKey = gpgField(run("gpg", "--with-colons", "--list-keys", "dev@example.com"), "sub", 4) + "!"
	} else {
		run("gpg", "--batch", "--passphrase", "", "--quick-generate-key", "Dev <dev@example.com>", "ed25519", "sign", "never")
	}

	dir := filepath.Join(home, "repo")
	run("git", "init", "-q", "-b", "main", "--object-format="+objectFormat, dir)

	for _, kv := range [][2]string{{"user.name", "Dev"}, {"user.email", "dev@example.com"}, {"gpg.format", "openpgp"}} {
		run("git", "-C", dir, "config", kv[0], kv[1])
	}

	if signingKey != "" {
		run("git", "-C", dir, "config", "user.signingkey", signingKey)
	}

	g := gitRepo{dir: dir}
	b := &bootstrapper{p: &prompter{yes: true}, g: g}

	if err := b.signing(); err != nil {
		t.Fatal(err)
	}

	file := filepath.Join(home, "config", "thyra", "allowed_pgp_keys.asc")
	if got := os.Getenv("THYRA_ALLOWED_PGP_KEYS"); got != file {
		t.Fatalf("THYRA_ALLOWED_PGP_KEYS = %q, want %q", got, file)
	}

	first, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	// Again: already trusted, nothing added.
	if err := b.signing(); err != nil {
		t.Fatal(err)
	}

	if again, _ := os.ReadFile(file); string(again) != string(first) {
		t.Error("a second bootstrap added the key again")
	}

	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("a: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := g.commit("signed with gpg", "a.yaml"); err != nil {
		t.Fatal(err)
	}

	opts := &gitOptions{repo: dir, branch: "main", pgpKeys: file, stateDir: t.TempDir()}

	planner, err := opts.planner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { planner.Source.Close() })

	head, err := planner.Source.Head(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	if head.Signer != "dev@example.com" || head.Subject != "signed with gpg" {
		t.Errorf("head: %+v", head)
	}
}

// Signing with x509 (gpgsm) is refused up front, with what to do instead.
func TestSigningKeyX509(t *testing.T) {
	isolateGit(t)

	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	if out, err := exec.Command("git", "-C", dir, "config", "gpg.format", "x509").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	if _, err := (gitRepo{dir: dir}).signingKey(); err == nil || !strings.Contains(err.Error(), "SSH and OpenPGP") {
		t.Errorf("x509: %v", err)
	}
}

// isolateGit keeps this machine's own git config (a signing key, say) out of a test.
func isolateGit(t *testing.T) {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// gpgField is field i of the first --with-colons record of a kind.
func gpgField(colons, kind string, i int) string {
	for _, line := range strings.Split(colons, "\n") {
		if f := strings.Split(line, ":"); f[0] == kind && len(f) > i {
			return f[i]
		}
	}

	return ""
}

// TestSSHSignedBySHA256Git: in a SHA-256 repository git keeps the signature in the
// gpgsig-sha256 header, not gpgsig.
func TestSSHSignedBySHA256Git(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("no ssh-keygen")
	}

	isolateGit(t)

	home := t.TempDir()
	key := filepath.Join(home, "id_ed25519")

	if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "dev", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}

	pub, err := os.ReadFile(key + ".pub")
	if err != nil {
		t.Fatal(err)
	}

	allowed := filepath.Join(home, "allowed_signers")
	if err := os.WriteFile(allowed, []byte(`dev@example.com namespaces="git" `+string(pub)), 0o600); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(home, "repo")
	for _, args := range [][]string{
		{"init", "-q", "-b", "main", "--object-format=sha256", dir},
		{"-C", dir, "config", "user.name", "Dev"},
		{"-C", dir, "config", "user.email", "dev@example.com"},
		{"-C", dir, "config", "gpg.format", "ssh"},
		{"-C", dir, "config", "gpg.ssh.program", "ssh-keygen"},
		{"-C", dir, "config", "user.signingkey", key + ".pub"},
		{"-C", dir, "commit", "-q", "-S", "--allow-empty", "-m", "signed with ssh"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}

	opts := &gitOptions{repo: dir, branch: "main", signers: allowed, stateDir: t.TempDir()}

	planner, err := opts.planner(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { planner.Source.Close() })

	if head, err := planner.Source.Head(context.Background(), ""); err != nil || head.Signer != "dev@example.com" {
		t.Errorf("head: %+v, %v", head, err)
	}
}
