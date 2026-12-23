package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// registryHost is the registry endpoint of an image repository, as Talos's
// RegistryAuthConfig names it: ghcr.io for ghcr.io/you/talos-installer.
func registryHost(repo string) string {
	host, _, _ := strings.Cut(repo, "/")

	return host
}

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

	var docs []*yaml.Node

	dec := yaml.NewDecoder(bytes.NewReader(data))

	for {
		var n yaml.Node

		err := dec.Decode(&n)
		if errors.Is(err, io.EOF) {
			return docs, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}

		docs = append(docs, &n)
	}
}

func loginName(n *yaml.Node) (kind, name string) {
	var head registryLogin
	_ = n.Decode(&head)

	return head.Kind, head.Name
}

// hasRegistryLogin reports whether the workspace, or ~/.config/thyra for every cluster,
// keeps a login for host.
func hasRegistryLogin(w *workspace.Workspace, host string) bool {
	for _, file := range []string{w.File(workspace.RegistryAuth), userRegistryAuth()} {
		docs, _ := readLogins(file)
		for _, d := range docs {
			if kind, name := loginName(d); kind == "RegistryAuthConfig" && name == host {
				return true
			}
		}
	}

	return false
}

// registryAuthDocs is what machines get from both registry-auth files: ~/.config/thyra's,
// for every cluster, and the cluster's own (file), which wins for the same registry.
func registryAuthDocs(file string) ([]byte, error) {
	var buf bytes.Buffer

	seen := map[string]bool{}

	for _, f := range []string{file, userRegistryAuth()} {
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

// readRegistryAuth is registryAuthDocs, as documents to render with.
func readRegistryAuth(file string) ([]render.Document, error) {
	data, err := registryAuthDocs(file)
	if err != nil {
		return nil, err
	}

	defer clear(data)

	return render.ParseSecretDocuments("registry logins", data)
}

// saveRegistryLogin keeps a login for host in file (a registry-auth.yaml), replacing an
// earlier one for the same host. Machines get it in their configs: thyra serve and
// thyra sync hold it with the secrets bundle.
func saveRegistryLogin(file, host, user, password string) error {
	docs, err := readLogins(file)
	if err != nil {
		return err
	}

	var buf bytes.Buffer

	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)

	for _, d := range docs {
		if kind, name := loginName(d); kind == "RegistryAuthConfig" && name == host {
			continue
		}

		if err := enc.Encode(d); err != nil {
			return err
		}
	}

	login := registryLogin{APIVersion: "v1alpha1", Kind: "RegistryAuthConfig", Name: host, Username: user, Password: password}
	if err := enc.Encode(&login); err != nil {
		return err
	}

	if err := enc.Close(); err != nil {
		return err
	}

	defer clear(buf.Bytes())

	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}

	return workspace.WritePrivate(file, buf.Bytes())
}

// askRegistryLogin asks for a read-only login for host and keeps it.
func askRegistryLogin(p *prompter, file, host string) error {
	if host == "ghcr.io" {
		hintf("For ghcr.io, use your GitHub user name, and a classic token with only read:packages")
	}

	user, err := p.ask("Which user name should the machines use for "+host+"?", "")
	if err != nil {
		return err
	}

	token, err := p.secret("Which password? (Or a read-only token)")
	if err != nil {
		return err
	}

	defer func() { token = "" }()

	if user == "" || token == "" {
		infof("No login saved for %s", host)

		return nil
	}

	if err := saveRegistryLogin(file, host, user, token); err != nil {
		return err
	}

	item(file, "the machines' login for "+host+". Git ignores it")

	return nil
}

// cmdRegistryLogin is thyra talos registry-login <host>: keep a login the machines pull
// images with (the installer, a mirror such as zot).
func cmdRegistryLogin(args []string) error {
	fs := flag.NewFlagSet("talos registry-login", flag.ContinueOnError)
	username := fs.String("username", "", "user name (asked when not given)")
	passwordStdin := fs.Bool("password-stdin", false, "read the password or token from standard input")
	user := fs.Bool("user", false, "save it in ~/.config/thyra for all your clusters, instead of in .thyra/ for this one")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return missing("a registry, e.g. ghcr.io or zot.example.com:5000", "thyra talos registry-login <host> [--username <name>] [--password-stdin]")
	}

	file := userRegistryAuth()

	if !*user {
		w, err := needWorkspace()
		if err != nil {
			return fmt.Errorf("%w (or use --user to save it for all your clusters)", err)
		}

		file = w.File(workspace.RegistryAuth)
	}

	host := registryHost(pos[0])

	if *username == "" || !*passwordStdin {
		return askRegistryLogin(newPrompter(false), file, host)
	}

	data, err := io.ReadAll(io.LimitReader(os.Stdin, 64<<10))
	if err != nil {
		return err
	}

	defer clear(data)

	if err := saveRegistryLogin(file, host, *username, strings.TrimSpace(string(data))); err != nil {
		return err
	}

	item(file, "the machines' login for "+host+". It's saved with the secrets bundle, and isn't in git")

	return nil
}
