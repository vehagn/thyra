package render

import (
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
)

// The issuer of the pods' tokens follows the endpoint. If the endpoint changes, the API server
// turns down the tokens they have, unless a document of the control planes says otherwise.
func TestDroppedIssuer(t *testing.T) {
	const was, is = "https://192.0.2.10:6443", "https://192.0.2.9:6443"

	config := func(role, endpoint, issuer string) []byte {
		dir := t.TempDir()
		copyDir(t, repoTalos+"/common", dir+"/common")
		write(t, dir, "cluster.yaml", testdocs.Cluster(endpoint, "v1.15.0"))
		write(t, dir, "machines/m.yaml", testdocs.Machines(testdocs.M{Name: "m", Role: role, UUID: "u"}))

		if issuer != "" {
			write(t, dir, "controlplane/issuer.yaml", "apiVersion: v1alpha1\nkind: KubeServiceAccountConfig\n"+issuer)
		}

		inv, err := LoadInventory(dir)
		if err != nil {
			t.Fatal(err)
		}

		r := newRenderer(t, dir)
		r.TalosVersion = "v1.15.0"

		res, err := r.Machine(inv.Cluster, inv.Machines[0])
		if err != nil {
			t.Fatal(err)
		}

		return res.Config
	}

	for _, test := range []struct{ name, role, endpoint, issuer, want string }{
		{"the same endpoint", "controlplane", was, "", ""},
		{"another one", "controlplane", is, "", was},
		{"another one, on a worker", "worker", is, "", ""},
		{"the old one as the issuer", "controlplane", is, "issuer: {issuerURL: '" + was + "'}\n", ""},
		{"accepted next to the new one", "controlplane", is, "accepted: {issuers: ['" + was + "'], audiences: ['" + is + "', '" + was + "']}\n", ""},
		{"accepted, but not for its audience", "controlplane", is, "accepted: {issuers: ['" + was + "']}\n", was},
	} {
		change, err := Compare(config(test.role, was, ""), config(test.role, test.endpoint, test.issuer))
		if err != nil || change.Issuer != test.want || change.Network {
			t.Errorf("%s: %+v, %v, want the issuer %q", test.name, change, err, test.want)
		}
	}
}
