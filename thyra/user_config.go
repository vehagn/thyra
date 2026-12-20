package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/vehagn/thyra/thyra/api/v1alpha1"
	"github.com/vehagn/thyra/thyra/workspace"
)

// userConfigDir is thyra's folder for a person's own settings: $XDG_CONFIG_HOME/thyra,
// else ~/.config/thyra, on macOS too. It holds allowed_signers, config.yaml (the
// UserConfig) and registry-auth.yaml (logins shared by every cluster).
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

func userConfigFile() string { return filepath.Join(userConfigDir(), "config.yaml") }

// userRegistryAuth is the registry logins every cluster's machines get, beside their own.
func userRegistryAuth() string { return filepath.Join(userConfigDir(), workspace.RegistryAuth) }

// loadUserConfig reads the UserConfig; without one it is empty.
func loadUserConfig() (*v1alpha1.UserConfig, error) {
	file := userConfigFile()

	cfgs, err := v1alpha1.DecodeFile(file, v1alpha1.KindUserConfig, func() *v1alpha1.UserConfig { return &v1alpha1.UserConfig{} })
	if errors.Is(err, os.ErrNotExist) {
		return &v1alpha1.UserConfig{
			TypeMeta: v1alpha1.TypeMeta{APIVersion: v1alpha1.APIVersion, Kind: v1alpha1.KindUserConfig},
			Metadata: v1alpha1.ObjectMeta{Name: "user"},
		}, nil
	}

	if err != nil {
		return nil, err
	}

	if len(cfgs) != 1 {
		return nil, fmt.Errorf("%s: want one UserConfig, not %d", file, len(cfgs))
	}

	return cfgs[0], nil
}

func saveUserConfig(c *v1alpha1.UserConfig) error {
	data, err := v1alpha1.Marshal(c)
	if err != nil {
		return err
	}

	header := "# Your own thyra settings, for every cluster: thyra context changes the clusters.\n"

	return workspace.WritePrivate(userConfigFile(), append([]byte(header), data...))
}

// clusterPath is where a known cluster's checkout is.
func clusterPath(c *v1alpha1.UserConfig, name string) (string, bool) {
	for _, k := range c.Spec.Clusters {
		if k.Name == name {
			return k.Path, true
		}
	}

	return "", false
}

// currentClusterWorkspace is the workspace of the UserConfig's current cluster, for
// commands run outside every cluster repository.
func currentClusterWorkspace() (*workspace.Workspace, error) {
	c, err := loadUserConfig()
	if err != nil {
		return nil, err
	}

	path, ok := clusterPath(c, c.Spec.CurrentCluster)
	if !ok {
		return nil, workspace.ErrNotFound
	}

	w, err := workspace.Open(path)
	if err != nil {
		return nil, fmt.Errorf("the current cluster %s (thyra context): %w", c.Spec.CurrentCluster, err)
	}

	return w, nil
}

// rememberCluster adds a cluster repository to the UserConfig, or moves it, and makes it
// the current one.
func rememberCluster(name, path string) error {
	c, err := loadUserConfig()
	if err != nil {
		return err
	}

	c.Spec.Clusters = slices.DeleteFunc(c.Spec.Clusters, func(k v1alpha1.KnownCluster) bool {
		return k.Name == name || k.Path == path
	})
	c.Spec.Clusters = append(c.Spec.Clusters, v1alpha1.KnownCluster{Name: name, Path: path})
	c.Spec.CurrentCluster = name

	return saveUserConfig(c)
}

// applyUserDefaults fills in init's flags that were not given from the UserConfig's
// defaults; they then count as given, so the wizard doesn't ask.
func applyUserDefaults(o *bootstrapOptions) error {
	c, err := loadUserConfig()
	if err != nil {
		return err
	}

	d := c.Spec.Defaults

	str := func(flag string, dst *string, v string) {
		if !o.set[flag] && v != "" {
			*dst, o.set[flag] = v, true
		}
	}

	str("arch", &o.arch, d.Arch)
	str("tls", &o.tlsMode, d.TLS)
	str("acme-email", &o.acmeEmail, d.ACMEEmail)
	str("installer", &o.installer, d.Installer)
	str("zot", &o.zot, d.Zot)

	if !o.set["secure-boot"] && d.SecureBoot != nil {
		o.secureBoot, o.set["secure-boot"] = *d.SecureBoot, true
	}

	if !o.set["flux-operator"] && d.FluxOperator != nil {
		o.flux, o.set["flux-operator"] = *d.FluxOperator, true
	}

	if !o.set["tuppr"] && d.Tuppr != nil {
		o.tuppr, o.set["tuppr"] = *d.Tuppr, true
	}

	return nil
}

// cmdContextList lists the clusters thyra knows, the current one marked.
func cmdContextList(args []string) error {
	fs := flag.NewFlagSet("context list", flag.ContinueOnError)

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	c, err := loadUserConfig()
	if err != nil {
		return err
	}

	if len(c.Spec.Clusters) == 0 {
		fmt.Println("No clusters yet: thyra init makes one, thyra context add <folder> adds one.")

		return nil
	}

	here := ""
	if w, err := workspace.Find("."); err == nil {
		here = w.Root
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CURRENT\tNAME\tPATH")

	for _, k := range c.Spec.Clusters {
		mark := ""

		switch {
		case k.Name == c.Spec.CurrentCluster:
			mark = "*"
		case k.Path == here:
			mark = "(here)"
		}

		fmt.Fprintf(tw, "%s\t%s\t%s\n", mark, k.Name, k.Path)
	}

	return tw.Flush()
}

// cmdContextUse makes a known cluster the current one.
func cmdContextUse(args []string) error {
	fs := flag.NewFlagSet("context use", flag.ContinueOnError)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return errors.New("usage: thyra context use <name> (thyra context lists them)")
	}

	c, err := loadUserConfig()
	if err != nil {
		return err
	}

	if _, ok := clusterPath(c, pos[0]); !ok {
		return fmt.Errorf("no cluster %s: thyra context lists them, thyra context add <folder> adds one", pos[0])
	}

	c.Spec.CurrentCluster = pos[0]
	if err := saveUserConfig(c); err != nil {
		return err
	}

	okf("outside a cluster repository, thyra now acts on %s", ui.style(styleBold, pos[0]))

	return nil
}

// cmdContextAdd adds a cluster repository's checkout, under its cluster's name.
func cmdContextAdd(args []string) error {
	fs := flag.NewFlagSet("context add", flag.ContinueOnError)
	name := fs.String("name", "", "the name to know it by (default: its cluster's name)")

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	folder := "."
	if len(pos) == 1 {
		folder = pos[0]
	} else if len(pos) > 1 {
		return errors.New("usage: thyra context add [folder] [--name <name>]")
	}

	w, err := workspace.Find(folder)
	if err != nil {
		return fmt.Errorf("%s: no .thyra here or above (thyra init makes one): %w", folder, err)
	}

	n := *name
	if n == "" {
		n = workspaceClusterName(w)
	}

	if err := rememberCluster(n, w.Root); err != nil {
		return err
	}

	okf("%s: %s, now the current cluster", ui.style(styleBold, n), w.Root)

	return nil
}

// cmdContextRemove forgets a cluster; its folder stays as it is.
func cmdContextRemove(args []string) error {
	fs := flag.NewFlagSet("context remove", flag.ContinueOnError)

	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}

	if len(pos) != 1 {
		return errors.New("usage: thyra context remove <name>")
	}

	c, err := loadUserConfig()
	if err != nil {
		return err
	}

	n := len(c.Spec.Clusters)
	c.Spec.Clusters = slices.DeleteFunc(c.Spec.Clusters, func(k v1alpha1.KnownCluster) bool { return k.Name == pos[0] })

	if len(c.Spec.Clusters) == n {
		return fmt.Errorf("no cluster %s", pos[0])
	}

	if c.Spec.CurrentCluster == pos[0] {
		c.Spec.CurrentCluster = ""
	}

	if err := saveUserConfig(c); err != nil {
		return err
	}

	okf("forgot %s; its folder is as it was", pos[0])

	return nil
}

// cmdContextCurrent prints the cluster commands act on here: this repository's, else the
// current one.
func cmdContextCurrent(args []string) error {
	fs := flag.NewFlagSet("context current", flag.ContinueOnError)

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	w, err := findWorkspace()
	if err != nil {
		return fmt.Errorf("none here, and no current cluster (thyra context use <name>): %w", err)
	}

	fmt.Printf("%s\t%s\n", workspaceClusterName(w), w.Root)

	return nil
}

// workspaceClusterName is the name of the cluster in a workspace's cluster.yaml, else its
// folder's name.
func workspaceClusterName(w *workspace.Workspace) string {
	clusters, err := v1alpha1.DecodeFile(filepath.Join(w.ClusterDir(), "cluster.yaml"), v1alpha1.KindCluster,
		func() *v1alpha1.Cluster { return &v1alpha1.Cluster{} })
	if err == nil && len(clusters) == 1 {
		return clusters[0].Metadata.Name
	}

	return strings.ToLower(filepath.Base(w.Root))
}
