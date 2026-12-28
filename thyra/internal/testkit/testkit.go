// Package testkit has what the tests of several packages need: a cluster's folder, what is said on
// the screen, and a way to run a command.
package testkit

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/scaffold"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
)

// GiveStdin gives a command its standard input. There is only one, so the test runs by itself.
func GiveStdin(t *testing.T, text string) {
	t.Helper()
	alone(t)

	file := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}

	f, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}

	old := os.Stdin
	os.Stdin = f

	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

// FilesIn are the files in a folder with what is in them.
func FilesIn(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := map[string]string{}

	if err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}

		data, err := os.ReadFile(p)
		name, _ := filepath.Rel(dir, p)
		files[name] = string(data)

		return err
	}); err != nil {
		t.Fatal(err)
	}

	return files
}

// Secrets are keys for the tests that render configs and don't care whose they are.
var Secrets = sync.OnceValues(func() (*secrets.Bundle, error) { return render.ThrowawaySecrets("v1.15.0") })

// ClusterRepo is a repository as thyra init leaves it, with the bundle in .thyra/ and the
// cluster at endpoint, and makes it the current folder. It is no git checkout yet.
func ClusterRepo(t *testing.T, bundle *secrets.Bundle, endpoint string) *workspace.Workspace {
	t.Helper()

	w := NewWorkspaceIn(t, t.TempDir(), bundle)

	if _, err := scaffold.Write(w.Root, scaffold.Values{
		Name: "test", TalosVersion: "v1.14.7", Arch: "amd64", Endpoint: endpoint,
		EnrolmentURL: w.Context.Spec.Thyra.URL, TalosPath: w.Path(),
	}); err != nil {
		t.Fatal(err)
	}

	return w
}

// NewWorkspaceIn puts the bundle in a .thyra/ in dir, and makes dir the current folder.
func NewWorkspaceIn(t *testing.T, dir string, bundle *secrets.Bundle) *workspace.Workspace {
	t.Helper()

	w, err := workspace.Create(dir, v1alpha1.NewContext("local", v1alpha1.ContextSpec{
		Repository: v1alpha1.RepositorySpec{Branch: "main", Path: "machineconfig"},
		Thyra:      v1alpha1.ThyraSpec{URL: "https://192.0.2.5:8443"},
	}))
	if err != nil {
		t.Fatal(err)
	}

	data, err := yaml.Marshal(bundle)
	if err != nil {
		t.Fatal(err)
	}

	if err := workspace.WritePrivate(w.File(workspace.SecretsBundle), data); err != nil {
		t.Fatal(err)
	}

	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Chdir(dir)

	return w
}

// CaptureUI collects what the commands say on standard error, plain, for the test. Every test
// prints to the same place, so the test runs by itself.
func CaptureUI(t *testing.T) *bytes.Buffer {
	t.Helper()
	alone(t)

	var out bytes.Buffer

	t.Cleanup(ui.Capture(&out))

	return &out
}

// alone stops a test that also calls t.Parallel. One that changes what all the tests share would
// otherwise fail now and then, when another test happens to print or read at that moment. Go knows
// one such change itself, which is an environment variable, and stops a parallel test that makes
// it. That is all this variable is for.
func alone(t *testing.T) {
	t.Helper()

	t.Setenv("THYRA_TEST_ALONE", "1")
}

// NewWorkspace is a workspace for the repository at root, which follows branch. Nothing is written.
func NewWorkspace(t *testing.T, root, branch string) *workspace.Workspace {
	t.Helper()

	return &workspace.Workspace{Root: root, Context: &v1alpha1.Context{
		Spec: v1alpha1.ContextSpec{Repository: v1alpha1.RepositorySpec{Branch: branch, Path: "machineconfig"}},
	}}
}

// WriteScript writes a program that a test runs.
func WriteScript(t *testing.T, file, script string) {
	t.Helper()

	if err := os.WriteFile(file, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

// Run runs a command as tests do: plain, with the error returned.
func Run[R cli.Run | cli.RunIn](setup func(*flag.FlagSet) R, args ...string) error {
	c := cli.Command("test", "", "", setup)
	c.SilenceErrors, c.SilenceUsage = true, true
	c.SetArgs(args)

	return c.ExecuteContext(context.Background())
}

// Main runs a package's tests off the network. What they'd find there isn't theirs to decide,
// e.g. if the Image Factory has an image. Addresses on this machine don't go through the proxy.
//
// All of this is set once for every test, since one that sets it for itself can't run in parallel.
func Main(m *testing.M) {
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		_ = os.Setenv(name, "http://127.0.0.1:1")
	}

	// The Image Factory may be reached without a proxy, so it's away too.
	_ = os.Setenv("TALOS_FACTORY_URL", "http://127.0.0.1:1")

	// Nor do they see your own settings, or git's, or change them.
	_ = os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	dir, err := os.MkdirTemp("", "thyra-test-")
	if err != nil {
		panic(err)
	}

	_ = os.Setenv("XDG_CONFIG_HOME", dir)
	code := m.Run()

	_ = os.RemoveAll(dir)

	os.Exit(code)
}

// CiliumValues are the values that bootstrap/ installs Cilium with.
func CiliumValues(t *testing.T, root string) map[string]any {
	t.Helper()

	f, err := os.Open(filepath.Join(root, "bootstrap/10-cilium.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	for dec := yaml.NewDecoder(f); ; {
		var doc struct {
			Data map[string]string `yaml:"data"`
		}

		if err := dec.Decode(&doc); err != nil {
			t.Fatal(err)
		}

		if v, ok := doc.Data["values.yaml"]; ok {
			values := map[string]any{}
			if err := yaml.Unmarshal([]byte(v), &values); err != nil {
				t.Fatal(err)
			}

			return values
		}
	}
}
