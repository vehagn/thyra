package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/hardware"
)

func describeLink(l hardware.Link, reached bool) string {
	s := l.Name + "  " + l.PermanentAddr

	if l.BusPath != "" {
		s += ", bus " + l.BusPath
	}

	if l.Driver != "" {
		s += ", " + l.Driver
	}

	if sp := l.Speed(); sp != "" {
		s += ", " + sp
	} else {
		s += ", no cable"
	}

	if reached {
		s += ui.style(styleDim, "  (reached Thyra)")
	}

	return s
}

var aliasPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,14}$`)

// checkAlias accepts a link name: empty (keep Talos's), or a short lower-case name that
// can't be taken for a kernel's own (eth0, enp1s0) or another's (lo, br0).
func checkAlias(v string, taken []string) error {
	switch {
	case v == "":
		return nil
	case !aliasPattern.MatchString(v):
		return errors.New("lower case letters, digits, - and _, up to 15, starting with a letter")
	case slices.Contains(taken, v):
		return fmt.Errorf("%s is taken", v)
	}

	for _, p := range []string{"eth", "en", "wl", "ww", "lo", "bond", "br", "veth", "cilium", "lxc", "vxlan", "flannel", "kube", "dummy", "tun", "tap"} {
		if strings.HasPrefix(v, p) {
			return fmt.Errorf("%s… is how the kernel or a CNI names links: pick another", p)
		}
	}

	return nil
}

// nameLinks gives the machine's links names of your own (lan, ceph), the same on every
// machine built the same: LinkAliasConfig documents by bus path in common/links.yaml,
// asked on the first machine. A link without a bus path is named by its MAC, for this
// machine alone.
func (b *bootstrapper) nameLinks(name string, hw *machineHardware) error {
	file := filepath.Join(b.w.ClusterDir(), linksFile)

	known, err := readLinkAliases(file)
	if err != nil {
		return err
	}

	links := hw.report.Links

	if len(known) > 0 {
		for alias, bus := range known {
			i := slices.IndexFunc(links, func(l hardware.Link) bool { return l.BusPath == bus })
			if i < 0 {
				warnf("%s has no link at bus %s, which %s names %s", name, bus, linksFile, alias)

				continue
			}

			hw.aliases[links[i].Name] = alias
		}

		for kernel, alias := range hw.aliases {
			okf("%s is %s", kernel, alias)
		}

		return nil
	}

	if len(links) == 0 || !b.p.interactive() {
		return nil
	}

	hintf("name the links, as every machine like this one will have them (lan, ceph); empty keeps Talos's name")

	var (
		taken  []string
		common []hardware.Link
	)

	for _, l := range links {
		def := ""
		if l.Name == hw.lease.link && !slices.Contains(taken, "lan") {
			def = "lan"
		}

		answer, err := b.p.askValid("Name for "+describeLink(l, l.Name == hw.lease.link), def, func(v string) error {
			return checkAlias(strings.TrimSpace(v), taken)
		})
		if err != nil {
			return err
		}

		alias := strings.TrimSpace(answer)
		if alias == "" {
			continue
		}

		taken = append(taken, alias)
		hw.aliases[l.Name] = alias

		if l.BusPath != "" {
			common = append(common, l)

			continue
		}

		node, err := aliasDoc(alias, fmt.Sprintf("mac(link.permanent_addr) == %q", l.PermanentAddr))
		if err != nil {
			return err
		}

		hw.patches = append(hw.patches, node)
		warnf("%s has no bus path: %s is named by its MAC, in %s's Machine alone", l.Name, alias, name)
	}

	if len(common) == 0 {
		return nil
	}

	var buf strings.Builder

	buf.WriteString("# Names of your own for the machines' links, by where the NIC sits (its PCI bus\n")
	buf.WriteString("# path), so every machine built the same gets the same ones: use them in place of\n")
	buf.WriteString("# Talos's names (enp1s0) in LinkConfig, VIPs and the like. Written by Thyra from\n")
	buf.WriteString("# " + name + "'s hardware; a machine without a link here just doesn't get it.\n")

	for i, l := range common {
		if i > 0 {
			buf.WriteString("---\n")
		}

		fmt.Fprintf(&buf, "apiVersion: v1alpha1\nkind: LinkAliasConfig\nname: %s\nselector:\n  match: link.bus_path == %q\n", hw.aliases[l.Name], l.BusPath)
	}

	if err := os.WriteFile(file, []byte(buf.String()), 0o644); err != nil {
		return err
	}

	item(filepath.Join(b.w.Path(), linksFile), fmt.Sprintf("%d link name(s), by bus path", len(common)))

	return nil
}

var aliasBusPath = regexp.MustCompile(`(?s)name:\s*(\S+)\s*\nselector:\s*\n\s+match:\s*link\.bus_path == "([^"]+)"`)

// readLinkAliases reads the names common/links.yaml gives, by bus path.
func readLinkAliases(file string) (map[string]string, error) {
	data, err := os.ReadFile(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	out := map[string]string{}
	for _, m := range aliasBusPath.FindAllStringSubmatch(string(data), -1) {
		out[m[1]] = m[2]
	}

	return out, nil
}

func aliasDoc(name, match string) (yaml.Node, error) {
	type selector struct {
		Match string `yaml:"match"`
	}

	var n yaml.Node

	err := n.Encode(struct {
		APIVersion string   `yaml:"apiVersion"`
		Kind       string   `yaml:"kind"`
		Name       string   `yaml:"name"`
		Selector   selector `yaml:"selector"`
	}{"v1alpha1", "LinkAliasConfig", name, selector{match}})

	return n, err
}
