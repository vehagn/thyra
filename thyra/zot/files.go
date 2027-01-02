package zot

import (
	"cmp"
	"embed"
	"encoding/json"
	"io/fs"
	"strings"

	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/scaffold"
)

// files are what Thyra writes for zot, as templates. They have the paths and the users' names as they
// are, so those have to change along with the constants.
//
//go:embed files
var files embed.FS

// Config is zot's config.json: TLS, the htpasswd login (the machines may read, the admin
// may do anything, nobody else anything), an on-demand sync for every upstream, and the
// web UI with the search it needs.
func Config(port string, upstreams []Upstream) ([]byte, error) {
	return templates.Fill(files, "files/config.json.tmpl", struct {
		Port      string
		Upstreams []Upstream
	}{port, upstreams})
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
	return templates.Fill(files, "files/registry-cache.yaml.tmpl", struct {
		Address   string
		Upstreams []Upstream
		CA        string
	}{address, upstreams, string(caPEM)})
}

// Compose is a compose.yaml that runs zot from the folder it is in: for a NAS or any
// other host with docker compose or podman compose.
func Compose(port string) ([]byte, error) {
	return templates.Fill(files, "files/compose.yaml.tmpl", struct{ Image, Port string }{Image, port})
}

// Chart is zot's own Helm chart, as an OCI artifact.
const Chart = "oci://ghcr.io/project-zot/helm-charts/zot"

// ChartVersion is the version that we write.
// renovate: datasource=docker depName=ghcr.io/project-zot/helm-charts/zot
const ChartVersion = "0.2.3"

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

// Part is what Flux runs zot from: its folder in infrastructure/, with a HelmRelease.
func (c InCluster) Part() (scaffold.Part, error) {
	host, port, err := SplitAddress(c.Address)
	if err != nil {
		return scaffold.Part{}, err
	}

	content, _ := fs.Sub(files, "files/cluster")
	repository, tag, _ := strings.Cut(Image, ":")

	return scaffold.Part{Name: "zot", Files: content, Data: map[string]any{
		"Host": host, "Port": port, "StorageClass": c.StorageClass, "Size": cmp.Or(c.Size, "20Gi"),
		"Chart": Chart, "ChartVersion": ChartVersion, "Image": map[string]string{"Repository": repository, "Tag": tag},
	}}, nil
}

// ValuesFile is the values for a helm install without Flux.
func (c InCluster) ValuesFile() ([]byte, error) {
	part, err := c.Part()
	if err != nil {
		return nil, err
	}

	return templates.Fill(part.Files, "helm.yaml.tmpl", struct{ Module any }{part.Data})
}
