package zot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/scaffold"
)

func TestUpstreams(t *testing.T) {
	ups, err := Upstreams("ghcr.io", "http://192.0.2.1:5000", "registry.example.com")
	if err != nil {
		t.Fatal(err)
	}

	if len(ups) != len(DefaultUpstreams)+2 {
		t.Fatalf("want the defaults and two more, without the repeated ghcr.io: %v", ups)
	}

	lab := ups[len(DefaultUpstreams)]
	if !lab.Insecure || lab.Host != "192.0.2.1:5000" || lab.Prefix() != "192.0.2.1-5000" || lab.URL() != "http://192.0.2.1:5000" {
		t.Fatalf("plain-HTTP upstream: %+v prefix %s url %s", lab, lab.Prefix(), lab.URL())
	}

	if ups[0].URL() != "https://registry-1.docker.io" || ups[0].CredentialsHost() != "registry-1.docker.io" {
		t.Fatalf("docker.io is pulled from registry-1.docker.io, not %s", ups[0].URL())
	}

	for _, bad := range []string{"", "ghcr.io/you", "a b"} {
		if _, err := ParseUpstream(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
}

func TestAddress(t *testing.T) {
	for in, want := range map[string]string{
		"192.0.2.5":          "192.0.2.5:5443",
		"zot.example.com":    "zot.example.com:5443",
		"192.0.2.5:5443":     "192.0.2.5:5443",
		"[2001:db8::1]:5443": "[2001:db8::1]:5443",
	} {
		got, err := Address(in)
		if err != nil || got != want {
			t.Errorf("Address(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestConfig(t *testing.T) {
	ups, _ := Upstreams("http://192.0.2.1:5000")

	data, err := Config("5443", ups)
	if err != nil {
		t.Fatal(err)
	}

	var cfg struct {
		HTTP struct {
			Port   string   `json:"port"`
			Compat []string `json:"compat"`
			TLS    struct {
				Cert string `json:"cert"`
			} `json:"tls"`
			AccessControl struct {
				Repositories map[string]struct {
					Policies []struct {
						Users   []string `json:"users"`
						Actions []string `json:"actions"`
					} `json:"policies"`
					DefaultPolicy []string `json:"defaultPolicy"`
				} `json:"repositories"`
			} `json:"accessControl"`
		} `json:"http"`
		Extensions struct {
			Search struct {
				Enable bool `json:"enable"`
				CVE    any  `json:"cve"`
			} `json:"search"`
			UI struct {
				Enable bool `json:"enable"`
			} `json:"ui"`
			Trust struct {
				Enable bool `json:"enable"`
				Cosign bool `json:"cosign"`
			} `json:"trust"`
			Sync struct {
				CredentialsFile string `json:"credentialsFile"`
				Registries      []struct {
					URLs      []string `json:"urls"`
					OnDemand  bool     `json:"onDemand"`
					TLSVerify bool     `json:"tlsVerify"`
					Content   []struct {
						Destination string `json:"destination"`
					} `json:"content"`
				} `json:"registries"`
			} `json:"sync"`
		} `json:"extensions"`
	}

	if err := json.Unmarshal(data, &cfg); err != nil {
		t.Fatal(err)
	}

	if cfg.HTTP.Port != "5443" || cfg.HTTP.TLS.Cert != "/etc/zot/server.crt" {
		t.Errorf("http: %+v", cfg.HTTP)
	}

	// Without docker2s2 zot refuses to sync Docker v2 manifests (most of docker.io).
	if len(cfg.HTTP.Compat) != 1 || cfg.HTTP.Compat[0] != "docker2s2" {
		t.Errorf("compat: %v", cfg.HTTP.Compat)
	}

	all := cfg.HTTP.AccessControl.Repositories["**"]
	if len(all.DefaultPolicy) != 0 || len(all.Policies) != 1 || all.Policies[0].Users[0] != MachineUser ||
		strings.Join(all.Policies[0].Actions, ",") != "read" {
		t.Errorf("the machines may only read, nobody else anything: %+v", all)
	}

	// The UI to browse it with needs search; CVE scanning stays off.
	if !cfg.Extensions.UI.Enable || !cfg.Extensions.Search.Enable || cfg.Extensions.Search.CVE != nil {
		t.Errorf("ui and search, without CVE scanning: %+v", cfg.Extensions)
	}

	// zot checks thyra's signatures on the installers thyra builds.
	if !cfg.Extensions.Trust.Enable || !cfg.Extensions.Trust.Cosign {
		t.Errorf("trust: %+v", cfg.Extensions.Trust)
	}

	regs := cfg.Extensions.Sync.Registries
	if len(regs) != len(ups) {
		t.Fatalf("want a sync registry per upstream: %+v", regs)
	}

	last := regs[len(regs)-1]
	if !last.OnDemand || last.TLSVerify || last.URLs[0] != "http://192.0.2.1:5000" || last.Content[0].Destination != "/192.0.2.1-5000" {
		t.Errorf("the plain-HTTP upstream: %+v", last)
	}
}

func TestCredentialsFile(t *testing.T) {
	ups, _ := Upstreams()

	data, err := CredentialsFile(ups, map[string]Login{
		"docker.io":        {Username: "me", Password: "pw"},
		"zot.example:5000": {Username: "talos", Password: "x"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var creds map[string]Login
	if err := json.Unmarshal(data, &creds); err != nil {
		t.Fatal(err)
	}

	if len(creds) != 1 || creds["registry-1.docker.io"].Username != "me" {
		t.Fatalf("want only the docker.io login, by the host zot pulls from: %v", creds)
	}
}

func TestMirrorsFile(t *testing.T) {
	ups, _ := Upstreams("http://192.0.2.1:5000")

	data, err := MirrorsFile("192.0.2.5:5443", ups, []byte("-----BEGIN CERTIFICATE-----\nAA==\n-----END CERTIFICATE-----\n"))
	if err != nil {
		t.Fatal(err)
	}

	dec := yaml.NewDecoder(strings.NewReader(string(data)))

	mirrors := map[string][]string{}
	roots := 0

	for {
		var doc struct {
			Kind      string `yaml:"kind"`
			Name      string `yaml:"name"`
			Endpoints []struct {
				URL          string `yaml:"url"`
				OverridePath bool   `yaml:"overridePath"`
			} `yaml:"endpoints"`
			Certificates string `yaml:"certificates"`
		}

		if err := dec.Decode(&doc); err != nil {
			break
		}

		switch doc.Kind {
		case "RegistryMirrorConfig":
			for _, e := range doc.Endpoints {
				mirrors[doc.Name] = append(mirrors[doc.Name], e.URL)

				if strings.Contains(e.URL, "192.0.2.5:5443") && !e.OverridePath {
					t.Errorf("%s: zot's endpoint needs overridePath", doc.Name)
				}
			}
		case "TrustedRootsConfig":
			roots++

			if !strings.Contains(doc.Certificates, "BEGIN CERTIFICATE") {
				t.Errorf("TrustedRootsConfig without the CA")
			}
		}
	}

	if len(mirrors) != len(ups) || roots != 1 {
		t.Fatalf("want a mirror per upstream and the CA: %v, %d roots", mirrors, roots)
	}

	if got := mirrors["ghcr.io"]; len(got) != 1 || got[0] != "https://192.0.2.5:5443/v2/ghcr.io" {
		t.Errorf("ghcr.io: %v", got)
	}

	if got := mirrors["192.0.2.1:5000"]; len(got) != 2 || got[0] != "https://192.0.2.5:5443/v2/192.0.2.1-5000" || got[1] != "http://192.0.2.1:5000" {
		t.Errorf("a plain-HTTP upstream falls back over http: %v", got)
	}
}

func TestInCluster(t *testing.T) {
	c := InCluster{Address: "192.0.2.240", StorageClass: "local-path"}

	part, err := c.Part()
	if err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	if _, err := scaffold.WriteParts(root, scaffold.Values{TalosPath: "machineconfig", FluxPath: "clusters/home"}, part); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(filepath.Join(root, "infrastructure/storage/zot/helm-release.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	dec := yaml.NewDecoder(strings.NewReader(string(data)))

	var kinds []string

	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}

		kinds = append(kinds, doc["kind"].(string))

		if doc["kind"] != "HelmRelease" {
			continue
		}

		values := doc["spec"].(map[string]any)["values"].(map[string]any)
		svc := values["service"].(map[string]any)

		if svc["type"] != "LoadBalancer" || svc["port"] != 5443 ||
			svc["annotations"].(map[string]any)["lbipam.cilium.io/ips"] != "192.0.2.240" {
			t.Errorf("service: %v", svc)
		}

		if values["persistence"] != true || values["httpGet"].(map[string]any)["scheme"] != "HTTPS" {
			t.Errorf("values: %v", values)
		}

		if s := values["externalSecrets"].([]any)[0].(map[string]any); s["secretName"] != SecretName || s["mountPath"] != ConfigDir {
			t.Errorf("zot's config comes from the Secret: %v", s)
		}
	}

	if strings.Join(kinds, ",") != "OCIRepository,HelmRelease" {
		t.Fatalf("kinds: %v", kinds)
	}

	if _, err := (InCluster{}).Part(); err == nil {
		t.Error("no address: want an error")
	}
}

// The templates have zot's paths and users as they are, so they have to fit the constants.
func TestTemplatesFitTheConstants(t *testing.T) {
	ups, _ := Upstreams()

	config, err := Config("5443", ups)
	if err != nil {
		t.Fatal(err)
	}

	compose, err := Compose("5443")
	if err != nil {
		t.Fatal(err)
	}

	for text, wants := range map[string][]string{
		string(config):  {StorageDir, ConfigDir + "/" + CertFile, ConfigDir + "/" + KeyFile, ConfigDir + "/" + Htpasswd, ConfigDir + "/" + Credentials, `"` + MachineUser + `"`, `"` + AdminUser + `"`},
		string(compose): {Image, ConfigDir + "/" + ConfigFile, "./data:" + StorageDir, `"5443:5443"`},
	} {
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("no %s in\n%s", want, text)
			}
		}
	}
}
