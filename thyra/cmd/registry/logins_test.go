package registry

import (
	"strings"
	"testing"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"

	"github.com/vehagn/thyra/thyra/internal/testkit"
	"github.com/vehagn/thyra/thyra/workspace"
)

// What the machines need that isn't in git is a login for a registry. Any other document beside
// the logins is refused.
func TestReadRegistryAuth(t *testing.T) {
	w := testkit.NewWorkspaceIn(t, t.TempDir(), &secrets.Bundle{})

	if docs, err := LoginDocuments(w); err != nil || len(docs) != 0 {
		t.Fatalf("without logins: %v, %v", docs, err)
	}

	write := func(data string) {
		if err := workspace.WritePrivate(w.File(workspace.RegistryAuth), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}

	write("apiVersion: v1alpha1\nkind: RegistryAuthConfig\nname: ghcr.io\nusername: me\npassword: s3cret\n")

	if docs, err := LoginDocuments(w); err != nil || len(docs) != 1 || !strings.Contains(string(docs[0].Data), "s3cret") {
		t.Fatalf("docs %v, err %v", docs, err)
	}

	write("apiVersion: v1alpha1\nkind: SysctlConfig\nparams: {a: b}\n")

	if _, err := LoginDocuments(w); err == nil {
		t.Error("took a SysctlConfig")
	}
}
