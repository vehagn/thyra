// Package zot is a registry cache for a cluster's machines: zot (zotregistry.dev), run as
// a container by thyra, that pulls each image from its upstream the first time a machine
// asks for it and keeps it. The machines reach it through RegistryMirrorConfig documents,
// one per upstream, and fall back to the upstream itself when zot is down or doesn't
// answer, so a cache that has gone away never stops an install or an upgrade.
//
// Each upstream lands under its own prefix: ghcr.io/siderolabs/installer is
// <zot>/ghcr.io/siderolabs/installer, which a mirror reaches as
// https://<zot>/v2/ghcr.io with overridePath.
package zot

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

// Image is zot's container image, pinned.
// renovate: datasource=docker depName=ghcr.io/project-zot/zot
const Image = "ghcr.io/project-zot/zot:v2.1.24@sha256:d8e106547699efc16c0267d7ff29efd7b17d93ecfc8c3b4d76437c2a690d9030"

// DefaultPort is where zot listens unless the address says otherwise. Not 5000, the
// registry's usual port: macOS's AirPlay Receiver listens there (and on 7000).
const DefaultPort = "5443"

// Users in zot's htpasswd.
const (
	// MachineUser may only read: the machines pull with it.
	MachineUser = "talos"
	// AdminUser may push and delete: yours, for images of your own.
	AdminUser = "admin"
)

// Paths inside zot's container.
const (
	ConfigDir   = "/etc/zot"
	StorageDir  = "/var/lib/registry"
	ConfigFile  = "config.json"
	Htpasswd    = "htpasswd"
	Credentials = "credentials.json"
	// The certificate sits beside the config, so that one Kubernetes Secret (whose keys
	// can't hold a slash) carries all of it.
	CertFile = "server.crt"
	KeyFile  = "server.key"
)

// CosignKeysPath is where zot takes the public keys it checks signatures with (POST, the
// admin only). It keeps them in its storage, so they stay when its config changes.
const CosignKeysPath = "/v2/_zot/ext/cosign"

// DefaultUpstreams are the registries a Kubernetes cluster on Talos pulls from.
var DefaultUpstreams = []string{"docker.io", "ghcr.io", "registry.k8s.io", "quay.io", "factory.talos.dev"}

// Upstream is a registry zot caches.
type Upstream struct {
	// Host is the registry as image references name it: docker.io, or host:port.
	Host string
	// Insecure: it speaks plain HTTP (a lab's registry).
	Insecure bool
}

// ParseUpstream reads ghcr.io, or http://host:port for a registry without TLS.
func ParseUpstream(s string) (Upstream, error) {
	u := Upstream{Host: s}

	switch {
	case strings.HasPrefix(s, "http://"):
		u = Upstream{Host: strings.TrimPrefix(s, "http://"), Insecure: true}
	case strings.HasPrefix(s, "https://"):
		u.Host = strings.TrimPrefix(s, "https://")
	}

	u.Host = strings.TrimSuffix(u.Host, "/")

	if u.Host == "" || strings.ContainsAny(u.Host, "/ ") {
		return Upstream{}, fmt.Errorf("%q isn't a registry. It should look like ghcr.io or http://192.0.2.1:5000", s)
	}

	return u, nil
}

// Prefix is where zot keeps the upstream's images, and the path its mirror asks under:
// the host, with a port's colon as a dash, since repository names can't hold a colon.
func (u Upstream) Prefix() string { return strings.ReplaceAll(u.Host, ":", "-") }

// URL is where zot pulls from: Docker Hub's registry is registry-1.docker.io.
func (u Upstream) URL() string {
	if u.Insecure {
		return "http://" + u.Host
	}

	if u.Host == "docker.io" {
		return "https://registry-1.docker.io"
	}

	return "https://" + u.Host
}

// CredentialsHost is the key zot's credentials file has for the upstream.
func (u Upstream) CredentialsHost() string {
	h := strings.TrimPrefix(strings.TrimPrefix(u.URL(), "https://"), "http://")

	return h
}

// Upstreams turns the strings into upstreams, the defaults first, without repeats.
func Upstreams(extra ...string) ([]Upstream, error) {
	var out []Upstream

	seen := map[string]bool{}

	for _, s := range slices.Concat(DefaultUpstreams, extra) {
		u, err := ParseUpstream(s)
		if err != nil {
			return nil, err
		}

		if seen[u.Host] {
			continue
		}

		seen[u.Host] = true

		out = append(out, u)
	}

	return out, nil
}

// SplitAddress is the host and port of host[:port], DefaultPort when none is given.
func SplitAddress(address string) (host, port string, err error) {
	if address == "" {
		return "", "", fmt.Errorf("we need the address that the machines can reach zot at, either host or host:port")
	}

	host, port, err = net.SplitHostPort(address)
	if err != nil {
		if !strings.Contains(err.Error(), "missing port") {
			return "", "", fmt.Errorf("zot's address %q: %w", address, err)
		}

		host, port = strings.Trim(address, "[]"), DefaultPort
	}

	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("%q needs a port from 1 to 65535", address)
	}

	if host == "" || strings.ContainsAny(host, "/ ") {
		return "", "", fmt.Errorf("%q is neither a host nor host:port", address)
	}

	return host, port, nil
}

// Address is host:port with the default port filled in.
func Address(address string) (string, error) {
	host, port, err := SplitAddress(address)
	if err != nil {
		return "", err
	}

	return net.JoinHostPort(host, port), nil
}
