package main

import (
	"errors"
	"flag"
	"net/url"
	"os"
	"path/filepath"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/plan"
	"github.com/vehagn/thyra/thyra/workspace"
)

// clusterDir is the default of every --dir flag: THYRA_DIR (set from the workspace, an
// absolute path), else THYRA_PATH, else talos.
func clusterDir() string {
	return env("THYRA_DIR", env("THYRA_PATH", plan.DefaultPath))
}

// registryAuthFlag is --registry-auth: Talos registry logins that go with the secrets.
func registryAuthFlag(fs *flag.FlagSet) *string {
	return fs.String("registry-auth", env("THYRA_REGISTRY_AUTH", ""),
		"Talos RegistryAuthConfig documents, kept with the secrets and never in git: every machine gets them (THYRA_REGISTRY_AUTH)")
}

// allowedSignersDefault is where the keys Thyra trusts live on this workstation: outside
// every repository, so a commit can never change them.
func allowedSignersDefault() string {
	if dir := userConfigDir(); dir != "" {
		return filepath.Join(dir, "allowed_signers")
	}

	return ""
}

// findWorkspace is the workspace the current folder is in: THYRA_WORKSPACE if set (off:
// none), else .thyra in this folder or one above it, else the current cluster in
// ~/.config/thyra/config.yaml (thyra context).
func findWorkspace() (*workspace.Workspace, error) {
	switch root := os.Getenv("THYRA_WORKSPACE"); root {
	case "off":
		return nil, workspace.ErrNotFound
	case "":
		w, err := workspace.Find(".")
		if errors.Is(err, workspace.ErrNotFound) {
			return currentClusterWorkspace()
		}

		return w, err
	default:
		return workspace.Open(root)
	}
}

// applyWorkspace fills in, from the workspace the current folder is in, every THYRA_*
// setting that is not set already: so in a cluster repository the commands need no flags.
// What decides a setting is, in order: a flag, the environment, the workspace, a default.
// Outside a workspace (Thyra in its container, say) nothing changes.
func applyWorkspace() error {
	setDefault("THYRA_ALLOWED_SIGNERS", existing(allowedSignersDefault()))

	w, err := findWorkspace()
	if errors.Is(err, workspace.ErrNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	for k, v := range workspaceEnv(w) {
		setDefault(k, v)
	}

	return nil
}

// workspaceEnv is the settings a workspace stands for, as THYRA_* variables.
func workspaceEnv(w *workspace.Workspace) map[string]string {
	spec := w.Context.Spec

	// On this workstation Thyra follows the checkout itself: no token or network for the
	// repository, and a commit counts once it is committed, pushed or not. Thyra in the
	// cluster follows spec.repository.url, and thyra handover checks that the remote has
	// what was applied from here.
	repo := w.Root

	e := map[string]string{
		"THYRA_DIR":           w.ClusterDir(),
		"THYRA_REPO":          repo,
		"THYRA_BRANCH":        w.Branch(),
		"THYRA_PATH":          w.Path(),
		"THYRA_STATE_DIR":     w.File(workspace.StateDir),
		"THYRA_DATA":          w.File(workspace.StateDir),
		"THYRA_SECRETS":       existing(w.File(workspace.SecretsBundle)),
		"THYRA_REGISTRY_AUTH": existing(w.File(workspace.RegistryAuth)),
		"THYRA_TALOSCONFIG":   existing(w.File(workspace.TalosConfig)),
		"THYRA_KUBECONFIG":    existing(w.File(workspace.KubeConfig)),
		"THYRA_URL":           spec.Thyra.URL,
		"THYRA_LISTEN":        spec.Thyra.Listen,
		"ACME_EMAIL":          spec.Thyra.ACMEEmail,
	}

	if u, err := url.Parse(spec.Thyra.URL); err == nil && u.Hostname() != "" {
		e["THYRA_DOMAIN"] = u.Hostname()

		// Thyra here listens on the port machines reach it at, unless told otherwise.
		if e["THYRA_LISTEN"] == "" && u.Port() != "" {
			e["THYRA_LISTEN"] = ":" + u.Port()
		}
	}

	if t, err := w.ReadSecret(workspace.AdminToken); err == nil && t != "" {
		e["THYRA_ADMIN_TOKEN"] = t
		e["THYRA_ADMIN_TOKEN_SHA256"] = workspace.SHA256(t)
	}

	for k, file := range map[string]string{
		"THYRA_ADMIN_PASSWORD_HASH": workspace.PasswordHash,
		"CF_DNS_API_TOKEN":          workspace.CloudflareToken,
		"THYRA_REPO_TOKEN":          workspace.RepoToken,
	} {
		if v, err := w.ReadSecret(file); err == nil {
			e[k] = v
		}
	}

	switch spec.Thyra.TLS {
	case v1alpha1.TLSPrivateCA:
		e["THYRA_TLS"] = "files"
		e["THYRA_TLS_CERT"] = w.File(workspace.CADir, "server.crt")
		e["THYRA_TLS_KEY"] = w.File(workspace.CADir, "server.key")
		e["THYRA_CA_CERT"] = existing(w.File(workspace.CADir, "ca.crt"))
	case v1alpha1.TLSACME:
		e["THYRA_TLS"] = "acme"
	}

	return e
}

// setDefault sets an environment variable unless it is set already or v is empty.
func setDefault(k, v string) {
	if v == "" {
		return
	}

	if cur, ok := os.LookupEnv(k); ok && cur != "" {
		return
	}

	os.Setenv(k, v)
}

// existing is path if it exists, else empty.
func existing(path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}

	return path
}
