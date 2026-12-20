package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIgnoreResets(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".gitignore"), []byte("/.thyra/"), 0o644)

	for range 2 {
		if err := ignoreResets(root); err != nil {
			t.Fatal(err)
		}
	}

	data, _ := os.ReadFile(filepath.Join(root, ".gitignore"))
	if got := strings.Count(string(data), "/.thyra.reset-*/"); got != 1 || !strings.HasPrefix(string(data), "/.thyra/\n") {
		t.Fatalf(".gitignore:\n%s", data)
	}
}
