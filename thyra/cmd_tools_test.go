package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vehagn/thyra/thyra/internal/testdocs"
	"github.com/vehagn/thyra/thyra/workspace"
)

// A new token replaces the old one's hash in git, so that an ISO that got lost is of no use.
func TestNewToken(t *testing.T) {
	b := testHome(t, "")
	captureUI(t)

	hash := func(name string) string {
		t.Helper()

		token, err := b.w.NodeToken(name)
		if err != nil {
			t.Fatal(err)
		}

		return workspace.SHA256(token)
	}

	gone := strings.Repeat("ab", 32)
	own, shared := hash("node-1"), hash(sharedToken)
	uuid := func(n string) string { return "00000000-0000-0000-0000-00000000000" + n }

	file := func(name string) string { return machineFile(b.w.ClusterDir(), name) }
	if err := os.MkdirAll(filepath.Dir(file("node-1")), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(b.w.Root, testdocs.ClusterPath), []byte(testdocs.Cluster("https://192.0.2.10:6443", "v1.15.0")), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, m := range []testdocs.M{
		{Name: "node-1", Role: "controlplane", UUID: uuid("1"), TokenSHA256: own},
		{Name: "node-2", Role: "worker", UUID: uuid("2"), TokenSHA256: shared},
		{Name: "node-3", Role: "worker", UUID: uuid("3"), TokenSHA256: shared},
		{Name: "node-4", Role: "worker", UUID: uuid("4"), TokenSHA256: gone},
	} {
		if err := os.WriteFile(file(m.Name), []byte("# mine\n"+testdocs.Machines(m)), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	renew := func(name string) error {
		t.Helper()

		if err := b.reload(); err != nil {
			t.Fatal(err)
		}

		return newToken(b.w, b.inv, name)
	}

	has := func(name, want string) {
		t.Helper()

		if data, _ := os.ReadFile(file(name)); !strings.Contains(string(data), "tokenSha256: "+want+"\n") || !strings.HasPrefix(string(data), "# mine\n") {
			t.Errorf("want the hash %s in\n%s", want, data)
		}
	}

	// node-4's token isn't in .thyra any more, and node-5 isn't in git yet.
	for _, name := range []string{"node-1", "node-4", "node-5"} {
		if err := renew(name); err != nil {
			t.Fatal(err)
		}
	}

	if hash("node-1") == own {
		t.Error("node-1 has the old token")
	}

	has("node-1", hash("node-1"))
	has("node-4", hash("node-4"))
	has("node-2", shared)

	if err := renew("node-2"); err == nil || !strings.Contains(err.Error(), "thyra node iso shared --new-token") {
		t.Errorf("one of a shared ISO: %v", err)
	}

	if err := renew(sharedToken); err != nil {
		t.Fatal(err)
	}

	has("node-2", hash(sharedToken))
	has("node-3", hash(sharedToken))

	if hash(sharedToken) == shared {
		t.Error("the shared ISO has the old token")
	}
}
