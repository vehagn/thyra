package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/dustin/go-humanize"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

const backupUsage = `thyra backup [file or folder] [flags]: save what git doesn't have of the cluster in one encrypted file

The backup has the cluster's keys (.thyra/), and a snapshot of etcd, which has all that Kubernetes
knows. Together with the git repository, that's enough to manage the cluster from another computer,
or to set it up again from scratch. What your pods keep on their volumes isn't in it.

It's encrypted with a passphrase. In a script, give us that on standard input. By default, the
backup goes to your home folder. It can't be in the repository, where git would pick it up.

thyra restore opens it again. Without Thyra, age and tar do the same:
age -d <file> | tar xz
`

const restoreUsage = `thyra restore <file>: get the cluster's keys back from a backup

Run it in a clone of the cluster's repository. It puts .thyra/ back as it was when thyra backup
made the file, and never replaces keys that are there already.

If the cluster still runs, that's all it takes. If its machines are gone or wiped, start it again
with what Kubernetes knew at the time of the backup with thyra bootstrap --restore-etcd.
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

func cmdBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	keysOnly := fs.Bool("keys-only", false, "leave out the snapshot of etcd, e.g. when the cluster doesn't answer")
	opts := addGitFlags(fs)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) > 1 {
		return errors.New("a backup is one file: thyra backup [file or folder]")
	}

	w, err := needWorkspace()
	if err != nil {
		return err
	}

	if err := needSecrets(existing(w.File(workspace.SecretsBundle))); err != nil {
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

	ctx, stop := signalContext()
	defer stop()

	extra := map[string]string{} // the file's name in .thyra/ → where it is now

	if !*keysOnly && len(inv.ControlPlaneAddresses()) > 0 {
		tmp, err := os.MkdirTemp(w.Dir(), ".backup-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)

		name := snapshotName(inv.Cluster.Name, now)

		from, err := backupEtcd(ctx, opts, filepath.Join(tmp, name))
		if err != nil {
			return fmt.Errorf("%w. To back up only the keys, use --keys-only", err)
		}

		okf("Got a snapshot of etcd from %s", from)

		extra[path.Join(workspace.SnapshotsDir, name)] = filepath.Join(tmp, name)
	}

	pass, err := newPassphrase(newPrompter(false))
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
		return fmt.Errorf("we wrote %s, though it doesn't open: %w", file, err)
	}

	if st, err := os.Stat(file); err == nil {
		size = st.Size()
	}

	what := "the cluster's keys and etcd"
	if len(extra) == 0 {
		what = "the cluster's keys"
	}

	okf("Saved %s to %s (%d files, %s)", what, file, n, humanize.Bytes(uint64(size))) //nolint:gosec // never negative
	hintf("Copy it to another computer or a disk, and keep the passphrase somewhere else, e.g. in a password manager")

	if len(extra) > 0 {
		hintf("Make a new one now and then, since etcd in it is from today. What your pods keep on their volumes needs a backup of its own")
	}

	return nil
}

func backupEtcd(ctx context.Context, opts *gitOptions, out string) (from string, err error) {
	c, err := openCluster(ctx, opts)
	if err != nil {
		return "", err
	}
	defer c.Close()

	from, _, err = c.snapshot(ctx, out)

	return from, err
}

// backupFile is where the backup goes, by the argument: a file, a folder, or nothing.
func backupFile(w *workspace.Workspace, arg, cluster string, at time.Time) (string, error) {
	name := fmt.Sprintf("thyra-%s-%s.tar.gz.age", cluster, at.Format("2006-01-02-1504"))

	if arg == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("we need to know where the backup should go: thyra backup <file or folder> (%w)", err)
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
		return "", fmt.Errorf("%s is in the cluster's repository, and a backup in there is lost along with it. Choose a folder elsewhere", file)
	}

	if (gitRepo{dir: folder}).tracks(file) {
		return "", fmt.Errorf("git would pick up %s. Choose a folder that isn't in a repository", file)
	}

	if fileExists(file) {
		return "", fmt.Errorf("%s is already there. Choose another name", file)
	}

	return file, nil
}

// newPassphrase asks for a passphrase, twice on a terminal.
func newPassphrase(p *prompter) (string, error) {
	pass, err := p.secret(fmt.Sprintf("Passphrase for the backup? (At least %d characters. Without it, nobody can open the backup, you neither)", leastPassphrase))
	if err != nil {
		return "", err
	}

	if len(pass) < leastPassphrase {
		return "", fmt.Errorf("the passphrase has to be at least %d characters long. In a script, give it on standard input", leastPassphrase)
	}

	if !p.interactive() {
		return pass, nil
	}

	again, err := p.secret("The same passphrase again?")
	if err == nil && again != pass {
		err = errors.New("those two aren't the same. Nothing has been saved")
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
		case d.Type().IsRegular():
			return add(name, p)
		case d.IsDir():
			return nil
		}

		return fmt.Errorf("%s isn't a file. We only back up files, so put a copy of it there", p)
	}); err != nil {
		return err
	}

	for _, name := range sortedKeys(extra) {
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
		return errors.New("that's not the passphrase of this backup")
	case err != nil:
		return fmt.Errorf("%s isn't a backup from thyra backup: %w", file, err)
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
			return fmt.Errorf("%s has %q in it, which thyra backup doesn't write", file, h.Name)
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

func cmdRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return missing("the backup", "thyra restore <file>")
	}

	if _, err := os.Stat(pos[0]); err != nil {
		return err
	}

	root, err := (gitRepo{dir: "."}).run("rev-parse", "--show-toplevel")
	if err != nil {
		return errors.New("this isn't a git repository. Clone the cluster's repository, and run this in there")
	}

	root = strings.TrimSpace(root)
	w := &workspace.Workspace{Root: root}

	if (gitRepo{dir: root}).tracks(w.File(workspace.SecretsBundle)) {
		return fmt.Errorf("git doesn't ignore %s/ here, so the keys could end up in a commit. Add %s/ to .gitignore first", workspace.DirName, workspace.DirName)
	}

	pass, err := newPrompter(false).secret("Passphrase of the backup?")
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
		return fmt.Errorf("%s has no %s in it, so it isn't a backup of a cluster", pos[0], workspace.ContextFile)
	case !fileExists(filepath.Join(w.ClusterDir(), render.ClusterFile)):
		return fmt.Errorf("the backup is of a cluster in %s/, and there's no %s/%s here. Run this in a clone of its repository", w.Path(), w.Path(), render.ClusterFile)
	case len(there) > 0:
		aside := workspace.DirName + ".before"

		return fmt.Errorf("%s/ has files already that the backup has too, e.g. %s. If you want those from the backup, move it aside first with mv %s %s",
			workspace.DirName, there[0], filepath.Join(root, workspace.DirName), filepath.Join(root, aside))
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

	okf("The cluster's keys are back in %s", w.Dir())

	if snapshot == "" {
		hintf("The backup has no snapshot of etcd. If the cluster still runs, you can see how it's doing with %s", code("thyra status"))

		return nil
	}

	hintf("If the cluster still runs, you can see how it's doing with %s", code("thyra status"))
	hintf("If its machines are gone or wiped, start it again as it was on %s with %s", made.Local().Format("2 January 2006 at 15:04"),
		code("thyra bootstrap --restore-etcd "+path.Join(workspace.DirName, snapshot)))

	return nil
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
