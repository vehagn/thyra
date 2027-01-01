package flux

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

// The files in .thyra/flux-ssh/, which are also the keys of the Secret that Flux reads.
const (
	identity   = "identity"
	publicKey  = "identity.pub"
	knownHosts = "known_hosts"
)

var (
	syncURL        = regexp.MustCompile(`(?m)^\s+url: (\S+)$`)
	syncPullSecret = regexp.MustCompile(`(?m)^\s+pullSecret: (\S+)$`)
)

// keyURL is the address that Flux pulls from with the SSH key in .thyra/. It's empty if Flux pulls over
// HTTPS, or with a Secret of your own.
func keyURL(w *workspace.Workspace) string {
	data, err := os.ReadFile(filepath.Join(w.Root, scaffold.BootstrapPath(w.Path()), "20-flux.yaml"))
	if err != nil {
		return ""
	}

	from, secret := syncURL.FindSubmatch(data), syncPullSecret.FindSubmatch(data)
	if from == nil || secret == nil || string(secret[1]) != namespace || !strings.HasPrefix(string(from[1]), "ssh://") {
		return ""
	}

	return string(from[1])
}

// makeKey makes Flux's SSH key if there's none yet, and shows how to add it to the repository.
func makeKey(ui modules.UI, w *workspace.Workspace, made func(file, about string)) error {
	from := keyURL(w)
	if from == "" {
		return nil
	}

	if !w.Has(workspace.FluxSSHDir, identity) {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}

		block, err := ssh.MarshalPrivateKey(private, "flux")
		if err != nil {
			return err
		}

		sshKey, err := ssh.NewPublicKey(public)
		if err != nil {
			return err
		}

		if err := workspace.WritePrivate(w.File(workspace.FluxSSHDir, publicKey), ssh.MarshalAuthorizedKey(sshKey)); err != nil {
			return err
		}

		if err := workspace.WritePrivate(w.File(workspace.FluxSSHDir, identity), pem.EncodeToMemory(block)); err != nil {
			return err
		}

		made(workspace.FluxSSHDir+"/", "the SSH key that Flux pulls the repository with")

		if err := showKey(ui, w, from); err != nil {
			return err
		}
	}

	_, err := trustHost(ui, w, from)

	return err
}

// showKey shows the public key, and where it goes.
func showKey(ui modules.UI, w *workspace.Workspace, from string) error {
	public, err := os.ReadFile(w.File(workspace.FluxSSHDir, publicKey))
	if err != nil {
		return err
	}

	where := "Add this as a deploy key to the repository, without write access, before the bootstrap starts Flux"
	if u, err := url.Parse(from); err == nil && u.Hostname() == "github.com" {
		where += ":\nhttps://github.com/" + strings.TrimSuffix(strings.Trim(u.Path, "/"), ".git") + "/settings/keys/new"
	}

	for line := range strings.SplitSeq(where, "\n") {
		ui.Hint("%s", line)
	}

	ui.Copy(strings.TrimSpace(string(public)))

	return nil
}

// trustHost has Flux trust the same keys for the git host as you do. Without any, it says how to get
// them, and returns false.
func trustHost(ui modules.UI, w *workspace.Workspace, from string) (bool, error) {
	address, err := sshAddress(from)
	if err != nil {
		return false, err
	}

	file := w.File(workspace.FluxSSHDir, knownHosts)
	if keys, _ := hostKeys(address, file); len(keys) > 0 {
		return true, nil
	}

	home, _ := os.UserHomeDir()

	for _, f := range []string{filepath.Join(home, ".ssh", knownHosts), "/etc/ssh/ssh_known_hosts"} {
		keys, err := hostKeys(address, f)
		if err != nil {
			ui.Warn("Couldn't read %s (%v)", f, err)
		}

		if len(keys) == 0 {
			continue
		}

		var lines strings.Builder
		for _, k := range keys {
			fmt.Fprintln(&lines, knownhosts.Line([]string{address}, k))
		}

		return true, workspace.WritePrivate(file, []byte(lines.String()))
	}

	u, _ := url.Parse(from) // sshAddress has parsed it

	connect := "ssh -T " + cmp.Or(u.User.Username(), "git") + "@" + u.Hostname()
	if u.Port() != "" {
		connect += " -p " + u.Port()
	}

	ui.Warn("Flux needs to know the host key of %s, and it isn't in your ~/.ssh/known_hosts yet", u.Hostname())
	ui.Hint("Connect to it once with %s, check its fingerprint, and run this again", connect)

	return false, nil
}

// hostKeys are the keys that a known_hosts file has for an address. A file that isn't there has none.
func hostKeys(address, file string) ([]ssh.PublicKey, error) {
	if !workspace.Exists(file) {
		return nil, nil
	}

	check, err := knownhosts.New(file)
	if err != nil {
		return nil, err
	}

	// It only tells which keys it wants when it's given another one.
	public, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}

	other, err := ssh.NewPublicKey(public)
	if err != nil {
		return nil, err
	}

	var want *knownhosts.KeyError
	if err := check(address, &net.TCPAddr{}, other); !errors.As(err, &want) {
		return nil, err
	}

	keys := make([]ssh.PublicKey, len(want.Want))
	for i, k := range want.Want {
		keys[i] = k.Key
	}

	slices.SortFunc(keys, func(a, b ssh.PublicKey) int { return strings.Compare(a.Type(), b.Type()) })

	return keys, nil
}

// sshAddress is the host and port of an ssh:// URL.
func sshAddress(from string) (string, error) {
	u, err := url.Parse(from)
	if err != nil {
		return "", err
	}

	return net.JoinHostPort(u.Hostname(), cmp.Or(u.Port(), "22")), nil
}

// canRead checks that the key can read the repository, in the same way as Flux does.
func canRead(ctx context.Context, w *workspace.Workspace, from string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	address, err := sshAddress(from)
	if err != nil {
		return err
	}

	data, err := os.ReadFile(w.File(workspace.FluxSSHDir, identity))
	if err != nil {
		return err
	}

	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		return err
	}

	file := w.File(workspace.FluxSSHDir, knownHosts)

	trusted, err := hostKeys(address, file)
	if err != nil {
		return err
	}

	check, err := knownhosts.New(file)
	if err != nil {
		return err
	}

	// The host has more than one key, and has to use one that we know.
	var algorithms []string

	for _, k := range trusted {
		if k.Type() == ssh.KeyAlgoRSA {
			algorithms = append(algorithms, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256)
		}

		algorithms = append(algorithms, k.Type())
	}

	u, err := url.Parse(from)
	if err != nil {
		return err
	}

	var d net.Dialer

	conn, err := d.DialContext(ctx, "tcp", address)
	if err != nil {
		return err
	}
	defer conn.Close()

	if at, ok := ctx.Deadline(); ok {
		if err := conn.SetDeadline(at); err != nil {
			return err
		}
	}

	c, channels, requests, err := ssh.NewClientConn(conn, address, &ssh.ClientConfig{
		User: cmp.Or(u.User.Username(), "git"), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: check, HostKeyAlgorithms: algorithms,
	})
	if err != nil {
		if strings.Contains(err.Error(), "unable to authenticate") {
			return errors.New("the key isn't added to the repository")
		}

		return err
	}

	client := ssh.NewClient(c, channels, requests)
	defer client.Close()

	return uploadPack(client, u.Path)
}

// uploadPack asks for the repository's branches, and only looks at how the answer starts.
func uploadPack(client *ssh.Client, repository string) error {
	s, err := client.NewSession()
	if err != nil {
		return err
	}
	defer s.Close()

	var said strings.Builder

	s.Stderr = &said

	out, err := s.StdoutPipe()
	if err != nil {
		return err
	}

	if err := s.Start("git-upload-pack '" + strings.ReplaceAll(repository, "'", `'\''`) + "'"); err != nil {
		return err
	}

	// A line starts with its length, in four hexadecimal digits.
	start := make([]byte, 8)
	if _, err := io.ReadFull(out, start); err == nil {
		if _, err := strconv.ParseUint(string(start[:4]), 16, 32); err == nil && string(start[4:]) != "ERR " {
			return nil
		}
	}

	rest, _ := io.ReadAll(io.LimitReader(out, 1000))
	waited := s.Wait()

	return errors.New(cmp.Or(strings.Join(strings.Fields(said.String()), " "), strings.TrimSpace(string(rest)), fmt.Sprintf("git-upload-pack: %v", waited)))
}

// keyReady says if Flux can pull with its SSH key. Without that it would only fail, so it waits until
// you've added the key.
func keyReady(b modules.Bootstrap) (bool, error) {
	w, ui := b.Workspace(), b.UI()

	from := keyURL(w)
	if from == "" {
		return true, nil
	}

	const later = "We haven't started Flux yet. Run thyra bootstrap again once it can read the repository"

	// The Secret wasn't made without it.
	before := w.Has(workspace.FluxSSHDir, knownHosts)

	if ok, err := trustHost(ui, w, from); err != nil || !ok {
		ui.Warn(later)

		return false, err
	}

	for {
		err := canRead(context.Background(), w, from)
		if err == nil {
			break
		}

		ui.Warn("Flux can't read %s with its SSH key yet (%v)", from, err)

		if err := showKey(ui, w, from); err != nil {
			return false, err
		}

		again := false
		if ui.Interactive() {
			if again, err = ui.YesNo("Have you added it? (We then try again. With n, Flux has to wait for the next thyra bootstrap)", true); err != nil {
				return false, err
			}
		}

		if !again {
			ui.Warn(later)

			return false, nil
		}
	}

	ui.Info("Flux can read %s with its SSH key", from)

	if before {
		return true, nil
	}

	return true, pullSecret(context.Background(), b)
}

// SSHURL is the address that Flux fetches a repository from with an SSH key. It's empty if there's none.
func SSHURL(remote string) string {
	remote = strings.TrimSpace(remote)

	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Hostname() == "" || strings.Trim(u.Path, "/") == "" {
			return ""
		}

		switch u.Scheme {
		case "ssh", "git+ssh":
			return "ssh://" + cmp.Or(u.User.Username(), "git") + "@" + u.Host + u.Path
		case "https", "http": // its port is another one
			return "ssh://git@" + u.Hostname() + u.Path
		}

		return ""
	}

	user, host, path, ok := scp(remote)
	if !ok {
		return ""
	}

	return "ssh://" + cmp.Or(user, "git") + "@" + host + "/" + strings.TrimPrefix(path, "/")
}

// scp takes git's short form of an SSH address apart, which is [user@]host:path, as long as no slash
// comes before the colon.
func scp(remote string) (user, host, path string, ok bool) {
	host, path, ok = strings.Cut(remote, ":")
	if !ok || strings.Contains(host, "/") {
		return "", "", "", false
	}

	if at := strings.LastIndex(host, "@"); at >= 0 {
		user, host = host[:at], host[at+1:]
	}

	return user, host, path, host != "" && path != ""
}
