package zot

import (
	"cmp"
	"embed"
	"encoding/json"
	"strings"

	"github.com/vehagn/thyra/thyra/internal/templates"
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

// FluxManifests are a Namespace, an OCIRepository for zot's chart and a HelmRelease with
// the values: for a folder Flux applies.
func (c InCluster) FluxManifests() ([]byte, error) { return c.fill("files/cluster/flux.yaml.tmpl") }

// ValuesFile is the values for a helm install without Flux.
func (c InCluster) ValuesFile() ([]byte, error) { return c.fill("files/cluster/helm.yaml.tmpl") }

func (c InCluster) fill(file string) ([]byte, error) {
	host, port, err := SplitAddress(c.Address)
	if err != nil {
		return nil, err
	}

	repository, tag, _ := strings.Cut(Image, ":")

	return templates.Fill(files, file, map[string]any{
		"Host": host, "Port": port, "StorageClass": c.StorageClass, "Size": cmp.Or(c.Size, "20Gi"),
		"Chart": Chart, "ChartVersion": ChartVersion, "Image": map[string]string{"Repository": repository, "Tag": tag},
	})
}
