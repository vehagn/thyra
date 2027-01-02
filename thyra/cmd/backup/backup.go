// Package backup saves the cluster's keys and a snapshot of etcd in an encrypted file, and puts them back: thyra
// backup and thyra restore.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/dustin/go-humanize"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/role"
	flag "github.com/spf13/pflag"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/cmd/cluster"
	"github.com/vehagn/thyra/thyra/cmd/registry"
	"github.com/vehagn/thyra/thyra/git"
	"github.com/vehagn/thyra/thyra/internal/clusterdir"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/rollout"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// BackupUsage is the help of thyra backup.
const BackupUsage = `thyra backup [file or folder] [flags]: back up the cluster's keys and etcd to an encrypted file

The backup contains the cluster's keys (.thyra/) and a snapshot of etcd, which has the state of
Kubernetes. Together with the git repository, you can use it to manage the cluster from another
computer, or to set it up again from scratch. The data your pods keep on volumes isn't included, and
needs a backup of its own.

We ask for a passphrase to encrypt the backup with. A script can supply it on standard input. The
backup is saved in your home folder, unless you pick another file or folder outside the repository.

To restore it, use thyra restore. You can also open it without Thyra by running
age -d <file> | tar xz
`

// RestoreUsage is the help of thyra restore.
const RestoreUsage = `thyra restore <file>: restore the cluster's keys from a backup

Run this in a clone of the cluster's repository to get .thyra/ back as it was when the backup was
created. Existing keys are never overwritten.

If the cluster is still running, this is all you need to do. If the machines are gone or have been
wiped, you can then restore etcd as well with thyra bootstrap --restore-etcd.
`

// notBackedUp are what a backup leaves out of .thyra/: what we can make again, and what is of no
// use later. Snapshots are too: a backup gets a new one.
var notBackedUp = []string{
	workspace.ISODir, workspace.BuildDir, workspace.RenderDir, workspace.SnapshotsDir, workspace.WaitingDir,
	workspace.TalosConfig, workspace.KubeConfig, path.Join(workspace.ZotDir, "data"), path.Join(workspace.StateDir, "thyra.log"),
}

// leastPassphrase is how long a passphrase has to be: anyone with the file can try as many as
// they like.
const leastPassphrase = 12

// backupWork is scrypt's work factor, as a power of two: about a second for each try. Tests
// lower it.
var backupWork = 18

// CmdBackup writes the cluster's keys and a snapshot of its etcd to an encrypted file.
func CmdBackup(fs *flag.FlagSet) cli.RunIn {
	keysOnly := fs.Bool("keys-only", false, "only back up the keys, e.g. when the cluster doesn't answer")

	return func(ctx context.Context, w *workspace.Workspace, pos []string) error {
		if len(pos) > 1 {
			return errors.New("there can only be one file or folder: thyra backup [file or folder]")
		}

		bundle, err := (&cluster.Checkout{Workspace: w}).Bundle()
		if err != nil {
			return err
		}

		inv, err := render.LoadInventory(w.ClusterDir())
		if err != nil {
			return err
		}

		now := time.Now()

		file, err := backupFile(w, slices.Concat(pos, []string{""})[0], inv.Cluster.Name, now)
		if err != nil {
			return err
		}

		extra := map[string]string{} // the file's name in .thyra/ → where it is now

		tmp, err := os.MkdirTemp(w.Dir(), ".backup-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)

		// The machines get the logins of ~/.config/thyra too, and would lose those at the first sync
		// from another computer.
		logins, err := registry.LoginYAML(w.File(workspace.RegistryAuth))
		if err != nil {
			return err
		}
		defer clear(logins)

		if len(logins) > 0 {
			extra[workspace.RegistryAuth] = filepath.Join(tmp, workspace.RegistryAuth)
			if err := workspace.WritePrivate(extra[workspace.RegistryAuth], logins); err != nil {
				return err
			}
		}

		if !*keysOnly && len(inv.ControlPlaneAddresses()) > 0 {
			name := snapshotName(inv.Cluster.Name, now)

			from, err := backupEtcd(ctx, bundle, inv, filepath.Join(tmp, name))
			if err != nil {
				return fmt.Errorf("%w. You can back up the keys without etcd by using --keys-only", err)
			}

			ui.OK("Created a snapshot of etcd on %s", from)

			extra[path.Join(workspace.SnapshotsDir, name)] = filepath.Join(tmp, name)
		}

		pass, err := newPassphrase(ui.NewPrompter(false))
		if err != nil {
			return err
		}

		if err := writeBackup(file, w.Dir(), extra, pass); err != nil {
			return err
		}

		// Read back: a backup that doesn't open is only found out about when it's needed.
		var size int64

		n := 0
		if err := readBackup(file, pass, func(*tar.Header, io.Reader) error { n++; return nil }); err != nil {
			return fmt.Errorf("we saved the backup to %s, but couldn't open it again: %w", file, err)
		}

		if st, err := os.Stat(file); err == nil {
			size = st.Size()
		}

		what := "the cluster's keys and etcd"
		if len(extra) == 0 {
			what = "the cluster's keys"
		}

		ui.OK("Saved %s to %s (%d files, %s)", what, file, n, humanize.Bytes(uint64(size))) //nolint:gosec // never negative
		ui.Hint("Make sure to copy it to another computer or disk, and to keep the passphrase somewhere else, e.g. in a password manager")

		if len(extra) > 0 {
			ui.Hint("The state of Kubernetes changes all the time, so remember to create a new backup now and then. The data your pods keep on volumes isn't included")
		}

		return nil
	}
}

// backupEtcd saves an etcd snapshot from the first control plane node that answers to out. It mints
// an os:etcd:backup certificate, which can do nothing else.
func backupEtcd(ctx context.Context, bundle *secrets.Bundle, inv *render.Inventory, out string) (from string, err error) {
	cfg, err := rollout.TalosConfig(bundle, inv.ControlPlaneAddresses(), role.EtcdBackup)
	if err != nil {
		return "", err
	}

	machines := &rollout.TalosMachines{Config: cfg}

	var errs []error

	for _, m := range inv.Machines {
		if m.Address == "" || m.Role != "controlplane" {
			continue
		}

		if err = snapshotFrom(ctx, machines, m.Address, out); err == nil {
			return m.Name, nil
		}

		errs = append(errs, fmt.Errorf("%s: %w", m.Name, err))
	}

	return "", errors.Join(append([]error{errors.New("we couldn't create a snapshot on any of the control plane nodes")}, errs...)...)
}

func snapshotName(cluster string, at time.Time) string {
	return fmt.Sprintf("etcd-%s-%s.snapshot", cluster, at.UTC().Format("20060102T150405Z"))
}

func snapshotFrom(ctx context.Context, machines rollout.Machines, addr, out string) error {
	node, err := machines.Node(ctx, addr)
	if err != nil {
		return err
	}
	defer node.Close()

	s, ok := node.(rollout.Snapshotter)
	if !ok {
		return errors.New("snapshots are not supported")
	}

	f, err := os.CreateTemp(filepath.Dir(out), ".etcd-snapshot-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())

	_, err = s.Snapshot(ctx, f)
	if err == nil {
		err = f.Sync()
	}

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		return err
	}

	return os.Rename(f.Name(), out)
}

// backupFile is where the backup goes, by the argument: a file, a folder, or nothing.
func backupFile(w *workspace.Workspace, arg, cluster string, at time.Time) (string, error) {
	name := fmt.Sprintf("thyra-%s-%s.tar.gz.age", cluster, at.Format("2006-01-02-1504"))

	if arg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("we couldn't find your home folder, so tell us where to save the backup: thyra backup <file or folder> (%w)", err)
		}

		arg = home
	}

	if st, err := os.Stat(arg); err == nil && st.IsDir() {
		arg = filepath.Join(arg, name)
	}

	file, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}

	folder, err := filepath.EvalSymlinks(filepath.Dir(file))
	if err != nil {
		return "", fmt.Errorf("there's no folder %s", filepath.Dir(file))
	}

	root, err := filepath.EvalSymlinks(w.Root)
	if err != nil {
		return "", err
	}

	if rel, err := filepath.Rel(root, folder); err == nil && filepath.IsLocal(rel) {
		return "", fmt.Errorf("%s is inside the cluster's repository, so you'd lose both at the same time. Pick a folder somewhere else", file)
	}

	if (git.Repo{Dir: folder}).Tracks(file) {
		return "", fmt.Errorf("%s is inside a git repository, so it could end up in a commit. Pick a folder somewhere else", file)
	}

	if workspace.Exists(file) {
		return "", fmt.Errorf("%s already exists. Pick another name", file)
	}

	return file, nil
}

// newPassphrase asks for a passphrase, twice on a terminal.
func newPassphrase(p *ui.Prompter) (string, error) {
	pass, err := p.Secret(fmt.Sprintf("Which passphrase should we use? (At least %d characters. You can't open the backup without it)", leastPassphrase))
	if err != nil {
		return "", err
	}

	if len(pass) < leastPassphrase {
		return "", fmt.Errorf("the passphrase has to be at least %d characters long. A script can supply it on standard input", leastPassphrase)
	}

	if !p.Interactive() {
		return pass, nil
	}

	again, err := p.Secret("Type the passphrase again")
	if err == nil && again != pass {
		err = errors.New("the passphrases don't match. Nothing has been saved")
	}

	return pass, err
}

// writeBackup writes the files in dir, but for notBackedUp, and extra to a new encrypted file.
// Its paths start with .thyra/, so that it unpacks in the repository.
func writeBackup(file, dir string, extra map[string]string, pass string) (err error) {
	to, err := age.NewScryptRecipient(pass)
	if err != nil {
		return err
	}

	to.SetWorkFactor(backupWork)

	f, err := os.CreateTemp(filepath.Dir(file), ".thyra-backup-*") // only you can read it
	if err != nil {
		return err
	}

	defer os.Remove(f.Name())
	defer f.Close()

	enc, err := age.Encrypt(f, to)
	if err != nil {
		return err
	}

	zip := gzip.NewWriter(enc)
	out := tar.NewWriter(zip)

	add := func(name, from string) error {
		in, err := os.Open(from)
		if err != nil {
			return err
		}
		defer in.Close()

		st, err := in.Stat()
		if err != nil {
			return err
		}

		if err := out.WriteHeader(&tar.Header{
			Typeflag: tar.TypeReg, Name: path.Join(workspace.DirName, name), Mode: int64(st.Mode().Perm()), Size: st.Size(), ModTime: st.ModTime(),
		}); err != nil {
			return err
		}

		_, err = io.Copy(out, in)

		return err
	}

	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		name, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}

		name = filepath.ToSlash(name)

		switch {
		case slices.Contains(notBackedUp, name) || strings.HasPrefix(name, ".backup-"):
			if d.IsDir() {
				return fs.SkipDir
			}

			return nil
		case extra[name] != "": // that one instead
			return nil
		case d.Type().IsRegular():
			return add(name, p)
		case d.IsDir():
			return nil
		}

		return fmt.Errorf("%s isn't an ordinary file, so we can't back it up. Replace it with a copy of the file", p)
	}); err != nil {
		return err
	}

	for _, name := range slices.Sorted(maps.Keys(extra)) {
		if err := add(name, extra[name]); err != nil {
			return err
		}
	}

	for _, c := range []io.Closer{out, zip, enc} {
		if err := c.Close(); err != nil {
			return err
		}
	}

	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}

	return os.Rename(f.Name(), file)
}

// readBackup calls each with every file in a backup, by its name in .thyra/. It is an error if
// the file was changed or cut short, which may only show after the last one.
func readBackup(file, pass string, each func(*tar.Header, io.Reader) error) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()

	id, err := age.NewScryptIdentity(pass)
	if err != nil {
		return err
	}

	plain, err := age.Decrypt(f, id)

	switch {
	case errors.Is(err, age.ErrIncorrectIdentity):
		return errors.New("that's the wrong passphrase for this backup")
	case err != nil:
		return fmt.Errorf("%s isn't a backup from Thyra: %w", file, err)
	}

	zip, err := gzip.NewReader(plain)
	if err != nil {
		return err
	}

	in := tar.NewReader(zip)

	for {
		h, err := in.Next()
		if errors.Is(err, io.EOF) {
			_, err = io.Copy(io.Discard, zip) // to the end, for its checksums

			return err
		}

		if err != nil {
			return err
		}

		name, ours := strings.CutPrefix(h.Name, workspace.DirName+"/")
		if !ours || !filepath.IsLocal(name) || h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s contains %q, which doesn't belong in a backup from Thyra", file, h.Name)
		}

		h.Name = name

		if err := each(h, in); err != nil {
			return err
		}

		if _, err := io.Copy(io.Discard, in); err != nil {
			return err
		}
	}
}

// CmdRestore puts the keys of a backup back in a clone of the repository.
func CmdRestore(fs *flag.FlagSet) cli.Run {
	return func(_ context.Context, pos []string) error {
		if len(pos) != 1 {
			return cli.Missing("the backup", "thyra restore <file>")
		}

		if _, err := os.Stat(pos[0]); err != nil {
			return err
		}

		root, err := (git.Repo{Dir: "."}).Run("rev-parse", "--show-toplevel")
		if err != nil {
			return errors.New("this isn't a git repository. Clone the cluster's repository first, and run this inside it")
		}

		root = strings.TrimSpace(root)
		w := &workspace.Workspace{Root: root}

		if err := (git.Repo{Dir: root}).IgnoresKeys(); err != nil {
			return err
		}

		pass, err := ui.NewPrompter(false).Secret("What's the passphrase for the backup?")
		if err != nil {
			return err
		}

		// All of it once before we write anything: is it whole, and does it belong here?
		var (
			there    []string
			snapshot string
		)

		if err := readBackup(pos[0], pass, func(h *tar.Header, r io.Reader) error {
			if w.Has(filepath.FromSlash(h.Name)) {
				there = append(there, h.Name)
			}

			if path.Dir(h.Name) == workspace.SnapshotsDir {
				snapshot = h.Name
			}

			if h.Name != workspace.ContextFile {
				return nil
			}

			data, err := io.ReadAll(r)
			if err != nil {
				return err
			}

			w.Context, err = contextIn(data)

			return err
		}); err != nil {
			return err
		}

		switch {
		case w.Context == nil:
			return fmt.Errorf("%s doesn't contain %s, so it isn't a complete backup of a cluster", pos[0], workspace.ContextFile)
		case !workspace.Exists(clusterdir.ClusterFilePath(w)):
			return fmt.Errorf("the backup is for a cluster in %s/, but there's no %s here. Make sure to run this in a clone of that cluster's repository", w.Path(), clusterdir.ClusterFile(w))
		case len(there) > 0:
			// From here, which may be a folder in the repository.
			up, err := (git.Repo{Dir: "."}).Run("rev-parse", "--show-cdup")
			if err != nil {
				return err
			}

			return fmt.Errorf("%s/ already has some of the files in the backup, e.g. %s, and we don't overwrite them. "+
				"To use the ones from the backup, first move the folder out of the repository, so that the old keys don't end up in a commit, by running\n\n"+
				"mv %s%s ~/thyra-%s-before\n\nand then try again", workspace.DirName, there[0], strings.TrimSpace(up), workspace.DirName, clusterdir.ClusterName(w))
		}

		var made time.Time

		if err := readBackup(pos[0], pass, func(h *tar.Header, r io.Reader) error {
			if h.Name == snapshot {
				made = h.ModTime
			}

			return unpack(w.File(filepath.FromSlash(h.Name)), h, r)
		}); err != nil {
			return err
		}

		ui.OK("Restored the cluster's keys to %s", w.Dir())

		if snapshot == "" {
			ui.Hint("The backup doesn't have a snapshot of etcd. If the cluster is still running, you can take a look at it with %s", ui.Code("thyra status"))

			return nil
		}

		ui.Hint("If the cluster is still running, you can take a look at it with %s", ui.Code("thyra status"))
		ui.Hint("If the machines are gone or have been wiped, you can bring the cluster back to how it was on %s with %s", made.Local().Format("2 January 2006 at 15:04"),
			ui.Code("thyra bootstrap --restore-etcd "+path.Join(workspace.DirName, snapshot)))

		return nil
	}
}

// contextIn reads a Context from a context.yaml in a backup.
func contextIn(data []byte) (*v1alpha1.Context, error) {
	ctxs, err := v1alpha1.Decode(workspace.ContextFile, data, v1alpha1.KindContext, func() *v1alpha1.Context { return &v1alpha1.Context{} })
	if err != nil {
		return nil, err
	}

	if len(ctxs) != 1 {
		return nil, fmt.Errorf("its %s has %d clusters, not one", workspace.ContextFile, len(ctxs))
	}

	return ctxs[0], nil
}

// unpack writes one file of a backup. Only you can read .thyra/.
func unpack(file string, h *tar.Header, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}

	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fs.FileMode(h.Mode).Perm()|0o600) //nolint:gosec // permission bits
	if err != nil {
		return err
	}

	if _, err := io.Copy(f, r); err != nil { //nolint:gosec // our own archive, checked before
		f.Close()

		return err
	}

	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}

	return os.Chtimes(file, h.ModTime, h.ModTime)
}
