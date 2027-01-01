// Package workspace is a cluster repository's local side: the .thyra folder beside .git,
// which holds this workstation's Context and every secret the cluster has. Git never sees
// it: the folder is in .gitignore, and every file in it is readable only by you.
//
//	.thyra/
//	  context.yaml          Context: the repository, branch and folder; how Thyra runs here
//	  cluster-secrets.yaml  the Talos secrets bundle (back it up)
//	  ca/                   a private CA and Thyra's certificate
//	  repo-token            read access to a private repository, for Flux
//	  flux-ssh/             Flux's SSH key for the repository, and the git host's own keys
//	  registry-auth.yaml    logins the machines pull images with
//	  registry-push.yaml    the login that the cluster pushes the installers it builds with
//	  zot/                  the registry cache's config, logins, certificate and data
//	  secureboot/           Secure Boot signing keys (back them up)
//	  nodes/<name>.token    enrolment tokens, one per machine
//	  waiting/<name>/       a new machine whose install disk isn't settled yet, and the
//	                        throwaway keys to its Talos API until then
//	  talosconfig, kubeconfig  your own access, minted for a few hours
//	  state/                Thyra's state when it runs here (no secrets)
//	  render/<name>.yaml    machine configs as thyra render writes them, keys and all
//	  snapshots/            etcd snapshots, with every Kubernetes Secret in them
//	  iso/<name>.iso        boot media; each holds its machine's token
//	  build/                the imager's scratch space
package workspace

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
)

// DirName is the local folder's name, beside .git.
const DirName = ".thyra"

// Files in the folder.
const (
	ContextFile   = "context.yaml"
	SecretsBundle = "cluster-secrets.yaml"
	CADir         = "ca"
	RepoToken     = "repo-token"
	FluxSSHDir    = "flux-ssh"
	RegistryAuth  = "registry-auth.yaml"
	// RegistryPush holds the logins that the cluster pushes its own installers with.
	RegistryPush  = "registry-push.yaml"
	ZotDir        = "zot"
	SecureBootDir = "secureboot"
	// ImageSigningDir holds the key that signs the installers thyra builds.
	ImageSigningDir = "image-signing"
	NodesDir        = "nodes"
	WaitingDir      = "waiting"
	TalosConfig     = "talosconfig"
	KubeConfig      = "kubeconfig"
	StateDir        = "state"
	RenderDir       = "render"
	SnapshotsDir    = "snapshots"
	ISODir          = "iso"
	BuildDir        = "build"
)

// SharedToken names the token of a --shared-iso in NodesDir, and that ISO.
const SharedToken = "shared"

// PreviousFile is the Machine that a waiting machine takes the place of, beside its own in
// WaitingDir. It is there until the new one is settled.
const PreviousFile = "previous.yaml"

// Defaults for a Context's repository.
const (
	DefaultBranch = "main"
	DefaultPath   = "machineconfig"
)

// ErrNotFound means no .thyra folder in this folder or any above it.
var ErrNotFound = errors.New("this isn't a cluster repository, since there's no " + DirName + "/ here. Go to the one you have, or set up a new one with thyra init")

// Workspace is a repository checkout with a .thyra folder.
type Workspace struct {
	// Root is the checkout: the folder that holds .thyra.
	Root    string
	Context *v1alpha1.Context
}

// Find looks for .thyra/context.yaml in start and the folders above it.
func Find(start string) (*Workspace, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return nil, err
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, DirName, ContextFile)); err == nil {
			return Open(dir)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, ErrNotFound
		}

		dir = parent
	}
}

// CheckDir checks that .thyra in root is a folder, if it's there. A link could lead to one that
// git doesn't ignore, and the keys would then end up in a commit.
func CheckDir(root string) error {
	st, err := os.Lstat(filepath.Join(root, DirName))

	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !st.IsDir():
		return fmt.Errorf("%s has to be a folder, and not a link or a file, since it holds the cluster's keys. Take a look at where it leads, and remove it", filepath.Join(root, DirName))
	}

	return nil
}

// Open reads the workspace whose checkout is root.
func Open(root string) (*Workspace, error) {
	if err := CheckDir(root); err != nil {
		return nil, err
	}

	ctxs, err := v1alpha1.DecodeFile(filepath.Join(root, DirName, ContextFile), v1alpha1.KindContext,
		func() *v1alpha1.Context { return &v1alpha1.Context{} })
	if err != nil {
		return nil, err
	}

	if len(ctxs) != 1 {
		return nil, fmt.Errorf("%s: want one Context, not %d", filepath.Join(root, DirName, ContextFile), len(ctxs))
	}

	return &Workspace{Root: root, Context: ctxs[0]}, nil
}

// Create makes the .thyra folder in root, private, saves the Context, and makes sure git
// ignores the folder. An existing Context is overwritten with c.
func Create(root string, c *v1alpha1.Context) (*Workspace, error) {
	w := &Workspace{Root: root, Context: c}

	if err := CheckDir(root); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(w.Dir(), 0o700); err != nil {
		return nil, err
	}

	if err := os.Chmod(w.Dir(), 0o700); err != nil {
		return nil, err
	}

	if err := IgnoreInGit(root); err != nil {
		return nil, err
	}

	return w, w.Save()
}

// Save writes the Context.
func (w *Workspace) Save() error {
	data, err := yamldoc.Marshal(w.Context)
	if err != nil {
		return err
	}

	header := "# This workstation's view of the cluster. Not in git: .thyra/ holds the secrets.\n"

	return WritePrivate(w.File(ContextFile), append([]byte(header), data...))
}

// Dir is the .thyra folder.
func (w *Workspace) Dir() string { return filepath.Join(w.Root, DirName) }

// File is a path inside the .thyra folder.
func (w *Workspace) File(elem ...string) string {
	return filepath.Join(append([]string{w.Dir()}, elem...)...)
}

// Branch is the branch Thyra follows.
func (w *Workspace) Branch() string {
	return cmp.Or(w.Context.Spec.Repository.Branch, DefaultBranch)
}

// Path is the folder in the repository with the cluster's Talos documents, or a path inside it.
// cluster.yaml is beside it.
func (w *Workspace) Path(elem ...string) string {
	p := cmp.Or(w.Context.Spec.Repository.Path, DefaultPath)
	if len(elem) == 0 {
		return p
	}

	return filepath.Join(append([]string{p}, elem...)...)
}

// ClusterDir is the same folder in this checkout, or a path inside it.
func (w *Workspace) ClusterDir(elem ...string) string {
	return filepath.Join(w.Root, filepath.FromSlash(w.Path(elem...)))
}

// Bundle is the cluster's Talos secrets.
func (w *Workspace) Bundle() (*secrets.Bundle, error) {
	return secrets.LoadBundle(w.File(SecretsBundle))
}

// Has reports whether a file in the .thyra folder exists.
func (w *Workspace) Has(elem ...string) bool {
	return Exists(w.File(elem...))
}

// Rel is a file as it's called from the root of the repository.
func (w *Workspace) Rel(file string) string {
	if rel, err := filepath.Rel(w.Root, file); err == nil {
		return rel
	}

	return file
}

// Exists reports whether there's a file or folder at path.
func Exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// ReadSecret reads a one-line secret from the .thyra folder, trimmed.
func (w *Workspace) ReadSecret(name string) (string, error) {
	data, err := os.ReadFile(w.File(name))
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}

// EnsureToken returns the token in the named file, making a random one first if there is
// none. created says whether it was made now.
func (w *Workspace) EnsureToken(elem ...string) (token string, created bool, err error) {
	path := w.File(elem...)

	data, err := os.ReadFile(path)
	if err == nil {
		return strings.TrimSpace(string(data)), false, nil
	}

	if !errors.Is(err, fs.ErrNotExist) {
		return "", false, err
	}

	token, err = NewToken()
	if err != nil {
		return "", false, err
	}

	if err := WritePrivate(path, []byte(token+"\n")); err != nil {
		return "", false, err
	}

	return token, true, nil
}

// NodeToken is the enrolment token of the named machine, made the first time.
func (w *Workspace) NodeToken(name string) (string, error) {
	t, _, err := w.EnsureToken(NodesDir, name+".token")

	return t, err
}

// NewToken is 32 random bytes as hex.
func NewToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}

	return hex.EncodeToString(b), nil
}

// SHA256 is the lowercase hex sha256 of s, as Thyra compares tokens.
func SHA256(s string) string {
	sum := sha256.Sum256([]byte(s))

	return hex.EncodeToString(sum[:])
}

// WritePrivate writes a file only its owner can read, making its folders (private too).
// It replaces the file rather than rewriting it, so it is never readable by others, even
// if an older one was.
func WritePrivate(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}

// IgnoreInGit adds .thyra/ to root's .gitignore unless a line already covers it.
func IgnoreInGit(root string) error {
	path := filepath.Join(root, ".gitignore")

	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	for line := range strings.Lines(string(data)) {
		switch strings.TrimSpace(line) {
		case DirName, DirName + "/", "/" + DirName, "/" + DirName + "/":
			return nil
		}
	}

	var b bytes.Buffer

	b.Write(data)

	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		b.WriteByte('\n')
	}

	b.WriteString("# Thyra's local secrets and state: never in git.\n/" + DirName + "/\n")

	return os.WriteFile(path, b.Bytes(), 0o644)
}
