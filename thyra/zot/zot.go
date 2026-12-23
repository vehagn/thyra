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
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Image is zot's container image, pinned.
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

// String is the form ParseUpstream reads.
func (u Upstream) String() string {
	if u.Insecure {
		return "http://" + u.Host
	}

	return u.Host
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

// Config is zot's config.json: TLS, the htpasswd login (the machines may read, the admin
// may do anything, nobody else anything), an on-demand sync for every upstream, and the
// web UI with the search it needs.
func Config(port string, upstreams []Upstream) ([]byte, error) {
	type content struct {
		Prefix      string `json:"prefix"`
		Destination string `json:"destination"`
	}

	type registry struct {
		URLs       []string  `json:"urls"`
		OnDemand   bool      `json:"onDemand"`
		TLSVerify  bool      `json:"tlsVerify"`
		MaxRetries int       `json:"maxRetries"`
		RetryDelay string    `json:"retryDelay"`
		Content    []content `json:"content"`
	}

	registries := make([]registry, 0, len(upstreams))

	for _, u := range upstreams {
		registries = append(registries, registry{
			URLs:       []string{u.URL()},
			OnDemand:   true,
			TLSVerify:  !u.Insecure,
			MaxRetries: 3,
			RetryDelay: "10s",
			Content:    []content{{Prefix: "**", Destination: "/" + u.Prefix()}},
		})
	}

	cfg := map[string]any{
		"distSpecVersion": "1.1.1",
		"storage": map[string]any{
			"rootDirectory": StorageDir,
			"dedupe":        true,
			"gc":            true,
			"gcDelay":       "1h",
			"gcInterval":    "24h",
		},
		"http": map[string]any{
			"address": "0.0.0.0",
			"port":    port,
			// Many images upstream are Docker v2 manifests, not OCI: keep them as they are.
			"compat": []string{"docker2s2"},
			"tls": map[string]string{
				"cert": ConfigDir + "/" + CertFile,
				"key":  ConfigDir + "/" + KeyFile,
			},
			"auth": map[string]any{
				"htpasswd":  map[string]string{"path": ConfigDir + "/" + Htpasswd},
				"failDelay": 5,
			},
			"accessControl": map[string]any{
				"repositories": map[string]any{
					"**": map[string]any{
						"policies":      []map[string]any{{"users": []string{MachineUser}, "actions": []string{"read"}}},
						"defaultPolicy": []string{},
					},
				},
				"adminPolicy": map[string]any{
					"users":   []string{AdminUser},
					"actions": []string{"read", "create", "update", "delete"},
				},
			},
		},
		"log": map[string]string{"level": "info"},
		"extensions": map[string]any{
			// A web UI to browse what zot holds, at https://<zot>/home, behind the same
			// login: the UI needs search, which indexes what zot holds. No CVE scanning:
			// that downloads a vulnerability database, which a cache has no use for.
			"search": map[string]any{"enable": true},
			"ui":     map[string]any{"enable": true},
			// Signatures checked against the keys it was given (CosignKeysPath): thyra's,
			// for the installers thyra builds.
			"trust": map[string]any{"enable": true, "cosign": true},
			"sync": map[string]any{
				"enable":          true,
				"credentialsFile": ConfigDir + "/" + Credentials,
				"registries":      registries,
			},
		},
	}

	return json.MarshalIndent(cfg, "", "  ")
}

// Login is a user name and password for a registry.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// CredentialsFile is zot's credentials.json: its logins for upstreams, by the host it
// pulls from. Upstreams without a login are pulled anonymously.
func CredentialsFile(upstreams []Upstream, logins map[string]Login) ([]byte, error) {
	creds := map[string]Login{}

	for _, u := range upstreams {
		if l, ok := logins[u.Host]; ok {
			creds[u.CredentialsHost()] = l
		}
	}

	return json.MarshalIndent(creds, "", "  ")
}

// MirrorsFile is the Talos documents that send every machine's pulls through zot at
// address: a RegistryMirrorConfig per upstream, and zot's CA as a TrustedRootsConfig
// when it is a CA of your own (caPEM). None of it is secret: zot's login for the
// machines is a RegistryAuthConfig, kept with the secrets.
func MirrorsFile(address string, upstreams []Upstream, caPEM []byte) ([]byte, error) {
	var docs []any

	type endpoint struct {
		URL          string `yaml:"url"`
		OverridePath bool   `yaml:"overridePath,omitempty"`
	}

	type mirror struct {
		APIVersion string     `yaml:"apiVersion"`
		Kind       string     `yaml:"kind"`
		Name       string     `yaml:"name"`
		Endpoints  []endpoint `yaml:"endpoints"`
	}

	for _, u := range upstreams {
		m := mirror{
			APIVersion: "v1alpha1", Kind: "RegistryMirrorConfig", Name: u.Host,
			Endpoints: []endpoint{{URL: "https://" + address + "/v2/" + u.Prefix(), OverridePath: true}},
		}

		// Talos falls back to https://<host> by itself; a plain-HTTP upstream needs saying.
		if u.Insecure {
			m.Endpoints = append(m.Endpoints, endpoint{URL: "http://" + u.Host})
		}

		docs = append(docs, m)
	}

	if len(caPEM) > 0 {
		docs = append(docs, map[string]string{
			"apiVersion":   "v1alpha1",
			"kind":         "TrustedRootsConfig",
			"name":         "registry-cache",
			"certificates": string(caPEM),
		})
	}

	var b strings.Builder

	b.WriteString("# The registry cache (thyra zot): every pull goes through zot at " + address + ",\n")
	b.WriteString("# and straight to the registry when zot is down or doesn't answer.\n")
	b.WriteString("# Written by thyra zot config; run it again rather than edit this file.\n")

	var body bytes.Buffer

	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)

	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
	}

	if err := enc.Close(); err != nil {
		return nil, err
	}

	b.Write(body.Bytes())

	return []byte(b.String()), nil
}

// Compose is a compose.yaml that runs zot from the folder it is in: for a NAS or any
// other host with docker compose or podman compose.
func Compose(port string) []byte {
	return []byte(`# zot, the cluster's registry cache: docker compose up -d (or podman compose up -d)
# in this folder. Its storage is ./data.
services:
  zot:
    image: ` + Image + `
    command: ["serve", "` + ConfigDir + "/" + ConfigFile + `"]
    restart: unless-stopped
    # root in the container, without extra capabilities, so it can write ./data
    # whoever owns it on the host
    user: "0:0"
    read_only: true
    tmpfs: [/tmp]
    ports:
      - "` + port + ":" + port + `"
    volumes:
      - ./:` + ConfigDir + `:ro
      - ./data:` + StorageDir + `
`)
}

// Chart is zot's own Helm chart, as an OCI artifact, and the version thyra writes.
const (
	Chart        = "oci://ghcr.io/project-zot/helm-charts/zot"
	ChartVersion = "0.2.0"
)

// SecretName is the Kubernetes Secret, in Namespace, that holds what .thyra/zot holds:
// config.json, htpasswd, credentials.json and the certificate. It never goes in git.
const (
	Namespace  = "zot"
	SecretName = "zot"
)

// InCluster is how zot runs in the cluster.
type InCluster struct {
	// Address is where the machines reach it: a LoadBalancer IP (and port).
	Address string
	// StorageClass for a volume that keeps the cache across restarts; empty: none, the
	// cache starts empty with each new pod.
	StorageClass string
	// Size of that volume.
	Size string
}

// HelmValues are the values for zot's chart: zot's config from the Secret, TLS probes,
// a LoadBalancer at the address, no root and a read-only root filesystem.
func (c InCluster) HelmValues() (map[string]any, error) {
	host, port, err := SplitAddress(c.Address)
	if err != nil {
		return nil, err
	}

	tag := strings.TrimPrefix(Image, "ghcr.io/project-zot/zot:")

	v := map[string]any{
		"image": map[string]any{"repository": "ghcr.io/project-zot/zot", "tag": tag},
		// The config, logins and certificate thyra made: the Secret, mounted as /etc/zot.
		"externalSecrets": []map[string]string{{"secretName": SecretName, "mountPath": ConfigDir}},
		"extraArgs":       []string{"serve", ConfigDir + "/" + ConfigFile},
		"httpGet":         map[string]any{"scheme": "HTTPS", "port": mustAtoi(port)},
		"service": map[string]any{
			"type": "LoadBalancer",
			"port": mustAtoi(port),
			// The machines' mirrors name this address: pin it, in whichever way the
			// cluster's load balancer reads (Cilium LB IPAM, MetalLB).
			"annotations": map[string]string{
				"lbipam.cilium.io/ips":                host,
				"metallb.io/loadBalancerIPs":          host,
				"metallb.universe.tf/loadBalancerIPs": host,
			},
			"externalTrafficPolicy": "Local",
		},
		"strategy":           map[string]string{"type": "Recreate"},
		"podSecurityContext": map[string]any{"fsGroup": 65532, "seccompProfile": map[string]string{"type": "RuntimeDefault"}},
		"securityContext": map[string]any{
			"runAsNonRoot": true, "runAsUser": 65532, "runAsGroup": 65532,
			"readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false,
			"capabilities": map[string]any{"drop": []string{"ALL"}},
		},
		"extraVolumes":      []map[string]any{{"name": "tmp", "emptyDir": map[string]any{}}},
		"extraVolumeMounts": []map[string]any{{"name": "tmp", "mountPath": "/tmp"}},
	}

	if c.StorageClass != "" {
		size := c.Size
		if size == "" {
			size = "20Gi"
		}

		v["persistence"] = true
		v["pvc"] = map[string]any{"create": true, "storage": size, "storageClassName": c.StorageClass}
	}

	return v, nil
}

func mustAtoi(s string) int {
	n, _ := strconv.Atoi(s)

	return n
}

// FluxManifests are a Namespace, an OCIRepository for zot's chart and a HelmRelease with
// the values: for a folder Flux applies.
func (c InCluster) FluxManifests() ([]byte, error) {
	values, err := c.HelmValues()
	if err != nil {
		return nil, err
	}

	docs := []any{
		map[string]any{
			"apiVersion": "v1", "kind": "Namespace",
			"metadata": map[string]any{"name": Namespace},
		},
		map[string]any{
			"apiVersion": "source.toolkit.fluxcd.io/v1", "kind": "OCIRepository",
			"metadata": map[string]any{"name": "zot", "namespace": Namespace},
			"spec": map[string]any{
				"interval": "24h",
				"url":      Chart,
				"ref":      map[string]string{"tag": ChartVersion},
				"layerSelector": map[string]string{
					"mediaType": "application/vnd.cncf.helm.chart.content.v1.tar+gzip", "operation": "copy",
				},
			},
		},
		map[string]any{
			"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": map[string]any{"name": "zot", "namespace": Namespace},
			"spec": map[string]any{
				"interval": "1h",
				"chartRef": map[string]string{"kind": "OCIRepository", "name": "zot"},
				"values":   values,
			},
		},
	}

	var b bytes.Buffer

	b.WriteString("# zot, the machines' registry cache, in the cluster (thyra zot cluster). Its config,\n")
	b.WriteString("# logins and certificate are the Secret " + Namespace + "/" + SecretName + ", which thyra makes, never in git.\n")

	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)

	for _, d := range docs {
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
	}

	if err := enc.Close(); err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}

// ValuesFile is the values for a helm install without Flux.
func (c InCluster) ValuesFile() ([]byte, error) {
	values, err := c.HelmValues()
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer

	b.WriteString("# zot's chart values (thyra zot cluster). Without Flux:\n")
	b.WriteString("#   helm upgrade --install zot " + Chart + " --version " + ChartVersion + " -n " + Namespace + " -f values.yaml\n")
	b.WriteString("# The Secret " + Namespace + "/" + SecretName + " (config, logins, certificate) is thyra's, never in git.\n")

	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)

	if err := enc.Encode(values); err != nil {
		return nil, err
	}

	if err := enc.Close(); err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}
