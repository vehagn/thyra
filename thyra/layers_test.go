package main

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// commands is the folder of the commands' packages, as other packages import them.
const commands = "github.com/vehagn/thyra/thyra/cmd/"

// The commands are the top layer. The packages beside cmd/ are what they are made of, and don't
// know them, so each of those can be read, tested and changed with no command in mind.
func TestNothingBelowKnowsTheCommands(t *testing.T) {
	t.Parallel()

	err := filepath.WalkDir(".", func(file string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(file) != ".go" {
			return err
		}

		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}

		dir := filepath.ToSlash(filepath.Dir(file))

		for _, spec := range f.Imports {
			imported, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}

			if command, ok := strings.CutPrefix(imported, commands); ok && !mayImport(dir, command) {
				t.Errorf("%s imports %s. What it needs from there belongs in a package beside cmd/", file, imported)
			}
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// mayImport reports whether the package in dir may import a package of the commands.
func mayImport(dir, command string) bool {
	switch {
	case dir == "cmd/cli": // what every command shares builds on none of them
		return command == "cli"
	case dir == "." || strings.HasPrefix(dir, "cmd/"):
		return true
	}

	// testkit runs a command for the tests of all the others.
	return dir == "internal/testkit" && command == "cli"
}
