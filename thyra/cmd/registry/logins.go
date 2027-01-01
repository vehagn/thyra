// Package registry is how Thyra and the machines reach the registries: their logins, and zot, the registry
// cache.
//
// Its commands are thyra zot up, down, status, config and bundle, and thyra os registry-login.
package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	flag "github.com/spf13/pflag"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/cmd/cli"
	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/ui"
	"github.com/vehagn/thyra/thyra/workspace"
	"github.com/vehagn/thyra/thyra/zot"
)

// registryLogin is one RegistryAuthConfig, as .thyra/registry-auth.yaml keeps it.
type registryLogin struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Name       string `yaml:"name"`
	Username   string `yaml:"username,omitempty"`
	Password   string `yaml:"password,omitempty"`
}

// readLogins reads the documents in the registry-auth file, as nodes, so that the ones
// this command doesn't touch stay as they were.
func readLogins(file string) ([]*yaml.Node, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	defer clear(data)

	docs, err := yamldoc.Nodes(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}

	return docs, nil
}

func loginName(n *yaml.Node) (kind, name string) {
	var head registryLogin
	_ = n.Decode(&head)

	return head.Kind, head.Name
}

func isLogin(d *yaml.Node, host string) bool {
	kind, name := loginName(d)

	return kind == "RegistryAuthConfig" && name == host
}

// HasLogin reports whether the workspace, or ~/.config/thyra for every cluster,
// keeps a login for host.
func HasLogin(w *workspace.Workspace, host string) bool {
	for _, file := range []string{w.File(workspace.RegistryAuth), UserLogins()} {
		docs, _ := readLogins(file)
		if slices.ContainsFunc(docs, func(d *yaml.Node) bool { return isLogin(d, host) }) {
			return true
		}
	}

	return false
}

// LoginYAML is what machines get from both registry-auth files: ~/.config/thyra's,
// for every cluster, and the cluster's own (file), which wins for the same registry.
func LoginYAML(file string) ([]byte, error) {
	var buf bytes.Buffer

	seen := map[string]bool{}

	for _, f := range []string{file, UserLogins()} {
		if f == "" {
			continue
		}

		docs, err := readLogins(f)
		if err != nil {
			return nil, err
		}

		for _, d := range docs {
			kind, name := loginName(d)
			if seen[kind+"/"+name] {
				continue
			}

			seen[kind+"/"+name] = true

			out, err := yaml.Marshal(d)
			if err != nil {
				return nil, err
			}

			buf.WriteString("---\n")
			buf.Write(out)
		}
	}

	return buf.Bytes(), nil
}

// LoginDocuments is LoginYAML, as documents to render with.
func LoginDocuments(w *workspace.Workspace) ([]render.Document, error) {
	data, err := LoginYAML(w.File(workspace.RegistryAuth))
	if err != nil {
		return nil, err
	}

	defer clear(data)

	return render.ParseSecretDocuments("registry logins", data)
}

// SaveLogin keeps a login for host in file (a registry-auth.yaml), replacing an
// earlier one for the same host. Machines get it in their configs.
func SaveLogin(file, host, user, password string) error {
	docs, err := readLogins(file)
	if err != nil {
		return err
	}

	var login yaml.Node
	if err := login.Encode(registryLogin{APIVersion: "v1alpha1", Kind: "RegistryAuthConfig", Name: host, Username: user, Password: password}); err != nil {
		return err
	}

	docs = slices.DeleteFunc(docs, func(d *yaml.Node) bool { return isLogin(d, host) })

	data, err := yamldoc.Marshal(append(docs, &login)...)
	if err != nil {
		return err
	}

	defer clear(data)

	return workspace.WritePrivate(file, data)
}

// login is one that we ask for: who uses it, what we call it, and the scope it needs on ghcr.io.
type login struct{ who, about, scope string }

// AskPullLogin asks for a read-only login for host and keeps it.
func AskPullLogin(p *ui.Prompter, file, host string) error {
	return askLogin(p, file, host, pullLogin(host))
}

// AskPushLogin asks for a login that the cluster pushes to host with, and keeps it.
func AskPushLogin(p *ui.Prompter, file, host string) error {
	return askLogin(p, file, host, pushLogin(host))
}

func pullLogin(host string) login {
	return login{who: "the machines", about: "the machines' login for " + host, scope: "read:packages"}
}

func pushLogin(host string) login {
	return login{who: "the cluster", about: "the cluster's login for pushing to " + host, scope: "write:packages"}
}

func askLogin(p *ui.Prompter, file, host string, l login) error {
	if host == "ghcr.io" {
		ui.Hint("For ghcr.io, use your GitHub user name, and a classic token with only %s", l.scope)
	}

	user, err := p.Ask("Which user name should "+l.who+" use for "+host+"?", "")
	if err != nil {
		return err
	}

	token, err := p.Secret("Which password? (Or a token)")
	if err != nil {
		return err
	}

	defer func() { token = "" }()

	if user == "" || token == "" {
		ui.Info("No login saved for %s", host)

		return nil
	}

	if err := SaveLogin(file, host, user, token); err != nil {
		return err
	}

	ui.Item(file, l.about+". Git ignores it")

	return nil
}

// CmdLogin is thyra os registry-login <host>: keep a login the machines pull
// images with (the installer, a mirror such as zot).
func CmdLogin(fs *flag.FlagSet) cli.Run {
	username := fs.String("username", "", "user name (asked when not given)")
	passwordStdin := fs.Bool("password-stdin", false, "read the password or token from standard input")
	push := fs.Bool("push", false, "save it for the cluster to push installers with, instead of for the machines (see thyra os cluster-builds)")
	user := fs.Bool("user", false, "save it in ~/.config/thyra for all your clusters, instead of in .thyra/ for this one")

	return func(_ context.Context, pos []string) error {
		if len(pos) != 1 {
			return cli.Missing("a registry, e.g. ghcr.io or zot.example.com:5000", "thyra os registry-login <host> [--username <name>] [--password-stdin]")
		}

		if *push && *user {
			return errors.New("--push is for one cluster, so it doesn't go with --user")
		}

		host := Host(pos[0])
		file, l := UserLogins(), pullLogin(host)

		if !*user {
			w, err := workspace.Find(".")
			if err != nil {
				return fmt.Errorf("%w (or use --user to save it for all your clusters)", err)
			}

			file = w.File(workspace.RegistryAuth)

			if *push {
				file, l = w.File(workspace.RegistryPush), pushLogin(host)
			}
		}

		if *username == "" || !*passwordStdin {
			return askLogin(ui.NewPrompter(false), file, host, l)
		}

		data, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
		if err != nil {
			return err
		}

		defer clear(data)

		if err := SaveLogin(file, host, *username, strings.TrimSpace(string(data))); err != nil {
			return err
		}

		ui.Item(file, l.about+". It's saved with the secrets bundle, and isn't in git")

		return nil
	}
}

// userConfigDir is thyra's folder for a person's own settings: $XDG_CONFIG_HOME/thyra,
// else ~/.config/thyra, on macOS too. It holds
// registry-auth.yaml (logins shared by every cluster).
func userConfigDir() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}

		dir = filepath.Join(home, ".config")
	}

	return filepath.Join(dir, "thyra")
}

// UserLogins is the registry logins every cluster's machines get, beside their own.
func UserLogins() string { return filepath.Join(userConfigDir(), workspace.RegistryAuth) }

// Logins are the logins in the registry-auth files, by registry.
func Logins(file string) (map[string]zot.Login, error) {
	data, err := LoginYAML(file)
	if err != nil {
		return nil, err
	}

	return ParseLogins(data)
}

// ParseLogins are the logins in a registry-auth file's content, by registry. It clears data when
// it has them.
func ParseLogins(data []byte) (map[string]zot.Login, error) {
	defer clear(data)

	out := map[string]zot.Login{}

	docs, err := render.ParseSecretDocuments("registry logins", data)
	if err != nil {
		return nil, err
	}

	for _, d := range docs {
		var l registryLogin
		if err := yaml.Unmarshal(d.Data, &l); err != nil {
			return nil, err
		}

		if l.Kind == "RegistryAuthConfig" && l.Username != "" {
			out[l.Name] = zot.Login{Username: l.Username, Password: l.Password}
		}
	}

	return out, nil
}
