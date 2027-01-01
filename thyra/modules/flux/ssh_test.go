package flux

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/modules"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/workspace"
)

func TestSSHURL(t *testing.T) {
	t.Parallel()

	for in, want := range map[string]string{
		"git@github.com:vehagn/homelab.git":      "ssh://git@github.com/vehagn/homelab.git",
		"github.com:owner/repo":                  "ssh://git@github.com/owner/repo",
		"ssh://git@git.example.com:2222/a/b.git": "ssh://git@git.example.com:2222/a/b.git",
		"ssh://git.example.com/a/b.git":          "ssh://git@git.example.com/a/b.git",
		"https://github.com/owner/repo.git":      "ssh://git@github.com/owner/repo.git",
		"https://git.example.com:3000/a/b.git":   "ssh://git@git.example.com/a/b.git",
		"/srv/git/repo.git":                      "",
		"./a:b":                                  "",
		"file:///srv/git/repo.git":               "",
		"":                                       "",
	} {
		if got := SSHURL(in); got != want {
			t.Errorf("SSHURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// gitHost is an SSH server with one repository, home.git, for whoever has the key that it allows. It
// has two keys of its own.
type gitHost struct {
	address string
	keys    []ssh.PublicKey
	allowed atomic.Pointer[string]
}

func newGitHost(t *testing.T) *gitHost {
	t.Helper()

	h := &gitHost{}
	config := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if allowed := h.allowed.Load(); allowed == nil || *allowed != string(ssh.MarshalAuthorizedKey(key)) {
			return nil, fmt.Errorf("unknown key")
		}

		return nil, nil
	}}

	_, ed, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	for _, k := range []any{ed, ec} {
		signer, err := ssh.NewSignerFromKey(k)
		if err != nil {
			t.Fatal(err)
		}

		config.AddHostKey(signer)
		h.keys = append(h.keys, signer.PublicKey())
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { l.Close() })

	h.address = l.Addr().String()

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}

			go serveGit(conn, config)
		}
	}()

	return h
}

func serveGit(conn net.Conn, config *ssh.ServerConfig) {
	defer conn.Close()

	_, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}

	go ssh.DiscardRequests(requests)

	for c := range channels {
		channel, in, err := c.Accept()
		if err != nil {
			return
		}

		for r := range in {
			_ = r.Reply(r.Type == "exec", nil)

			if strings.Contains(string(r.Payload), "git-upload-pack '/home.git'") {
				fmt.Fprint(channel, "00327217a7c7e582c46cec22a130adf4b9d7d950fba0 HEAD\n0000")
			} else {
				fmt.Fprint(channel.Stderr(), "ERROR: Repository not found.\n")
			}

			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			channel.Close()
		}
	}
}

// terminal answers questions with what's in answers, and keeps what was said.
type terminal struct {
	modules.UI

	answers []bool
	said    strings.Builder
	// asked runs at each question.
	asked func()
}

func (u *terminal) Interactive() bool { return u.answers != nil }

func (u *terminal) YesNo(string, bool) (bool, error) {
	if u.asked != nil {
		u.asked()
	}

	a := u.answers[0]
	u.answers = u.answers[1:]

	return a, nil
}

func (u *terminal) Hint(format string, a ...any) { fmt.Fprintf(&u.said, format+"\n", a...) }
func (u *terminal) Info(format string, a ...any) { u.Hint(format, a...) }
func (u *terminal) Warn(format string, a ...any) { u.Hint(format, a...) }
func (u *terminal) Copy(line string)             { u.Hint("%s", line) }

// run is a bootstrap with the commit pushed already.
type run struct {
	w    *workspace.Workspace
	ui   *terminal
	kube kubernetes.Interface
}

func (r run) Workspace() *workspace.Workspace           { return r.w }
func (r run) UI() modules.UI                            { return r.ui }
func (r run) Kubernetes() (kubernetes.Interface, error) { return r.kube, nil }
func (run) Pushed(string) (bool, error)                 { return true, nil }
func (run) Done(string, string)                         {}

// withFlux is a repository where Flux pulls from there.
func withFlux(t *testing.T, from, secret string) *workspace.Workspace {
	t.Helper()

	w := testkit.NewWorkspace(t, t.TempDir(), "main")
	c := &modules.Cluster{Workspace: w, Values: scaffold.Values{Name: "home", TalosVersion: "v1.15.0", Arch: "amd64", TalosPath: "machineconfig", FluxPath: "clusters/home"}}

	part := New().Part()
	part.Data = &data{OperatorVersion: OperatorVersion, URL: from, Branch: "main", PullSecret: secret}

	if _, err := scaffold.Write(w.Root, c.Values, part); err != nil {
		t.Fatal(err)
	}

	return w
}

// Flux gets a key of its own and the host keys that you trust, and only starts once the key works.
func TestSSHKey(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	h := newGitHost(t)
	w := withFlux(t, "ssh://git@"+h.address+"/home.git", namespace)
	r := run{w: w, ui: &terminal{}, kube: fake.NewClientset()}

	var made []string

	secrets := func() {
		t.Helper()

		if err := makeKey(r.ui, w, func(file, _ string) { made = append(made, file) }); err != nil {
			t.Fatal(err)
		}
	}

	ready := func(want bool, says string) {
		t.Helper()

		if err := pullSecret(context.Background(), r); err != nil {
			t.Fatal(err)
		}

		if ok, err := New().Ready(r); ok != want || err != nil || !strings.Contains(r.ui.said.String(), says) {
			t.Errorf("ready is %t, %v, want %t and %q in\n%s", ok, err, want, says, r.ui.said.String())
		}

		r.ui.said.Reset()
	}

	// You have never connected to the git host: we don't trust whichever key it shows.
	secrets()
	ready(false, "isn't in your ~/.ssh/known_hosts yet")

	if _, err := r.kube.CoreV1().Secrets(namespace).Get(context.Background(), namespace, metav1.GetOptions{}); err == nil {
		t.Error("there's a Secret that Flux can't use")
	}

	// You only know one of its keys, and not the one that Go prefers.
	line := knownhosts.Line([]string{knownhosts.HashHostname(knownhosts.Normalize(h.address))}, h.keys[0])
	if err := workspace.WritePrivate(filepath.Join(home, ".ssh", "known_hosts"), []byte("other.example.com "+string(ssh.MarshalAuthorizedKey(h.keys[1]))+line+"\n")); err != nil {
		t.Fatal(err)
	}

	public := readFile(t, w.File(workspace.FluxSSHDir, publicKey))
	ready(false, public)

	// The same key the next time, and only listed once.
	secrets()

	if readFile(t, w.File(workspace.FluxSSHDir, publicKey)) != public || len(made) != 1 {
		t.Errorf("made %v, and the key may be another one", made)
	}

	// Yes, but it isn't there. Then it is.
	r.ui.answers = []bool{true, true}
	r.ui.asked = func() {
		if len(r.ui.answers) == 1 {
			h.allowed.Store(&public)
		}
	}
	ready(true, "the key isn't added to the repository")

	secret, err := r.kube.CoreV1().Secrets(namespace).Get(context.Background(), namespace, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range []string{identity, publicKey, knownHosts} {
		if secret.StringData[f] == "" || secret.StringData[f] != readFile(t, w.File(workspace.FluxSSHDir, f)) {
			t.Errorf("%s in the Secret is %q", f, secret.StringData[f])
		}
	}

	if st, err := os.Stat(w.File(workspace.FluxSSHDir, identity)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the key's file: %v, %v", st, err)
	}

	if err := canRead(context.Background(), w, "ssh://git@"+h.address+"/other.git"); err == nil || err.Error() != "ERROR: Repository not found." {
		t.Errorf("another repository: %v", err)
	}

	// The host has another key all of a sudden.
	wrong := knownhosts.Line([]string{h.address}, h.keys[1])
	wrong = strings.Replace(wrong, h.address, knownhosts.Normalize(h.address), 1)
	other := newGitHost(t)

	if err := workspace.WritePrivate(w.File(workspace.FluxSSHDir, knownHosts), []byte(strings.ReplaceAll(wrong, knownhosts.Normalize(h.address), knownhosts.Normalize(other.address)))); err != nil {
		t.Fatal(err)
	}

	if err := canRead(context.Background(), w, "ssh://git@"+other.address+"/home.git"); err == nil || !strings.Contains(err.Error(), "key mismatch") {
		t.Errorf("another host key: %v", err)
	}
}

func readFile(t *testing.T, file string) string {
	t.Helper()

	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

// Over HTTPS, or with a Secret of your own, there's no key to make or to wait for.
func TestNoSSHKey(t *testing.T) {
	t.Parallel()

	for _, x := range []struct{ from, secret string }{
		{"https://github.com/example/home.git", ""}, {"https://github.com/example/home.git", namespace}, {"ssh://git@github.com/example/home.git", "flux-ssh"},
	} {
		w := withFlux(t, x.from, x.secret)
		r := run{w: w, ui: &terminal{}, kube: fake.NewClientset()}

		if err := makeKey(r.ui, w, nil); err != nil || workspace.Exists(w.File(workspace.FluxSSHDir)) {
			t.Errorf("%v: made a key, %v", x, err)
		}

		if ok, err := New().Ready(r); !ok || err != nil {
			t.Errorf("%v: %t, %v", x, ok, err)
		}
	}
}
