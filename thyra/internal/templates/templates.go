// Package templates fills in the files that Thyra writes, e.g. Talos documents, Flux's manifests,
// and zot's settings. They're files in the folder of the package that writes them, so that they look
// like what comes out.
//
// A file that ends in .tmpl is a Go template with [[ ]] around what's filled in, since ${VARIABLES}
// and {{ }} mean something to Talos, Flux, and Helm. Other files are taken as they are.
package templates

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"text/template"

	"go.yaml.in/yaml/v4"
)

// Suffix is what the name of a template ends in, and what it's written without.
const Suffix = ".tmpl"

// Fill is a file with data filled in.
func Fill(files fs.FS, file string, data any) ([]byte, error) {
	text, err := fs.ReadFile(files, file)
	if err != nil || !strings.HasSuffix(file, Suffix) {
		return text, err
	}

	t, err := template.New(file).Delims("[[", "]]").Option("missingkey=error").Funcs(template.FuncMap{
		"indent": Indent,
		"join":   strings.Join,
		"json":   toJSON,
		"list":   list,
		"yaml":   toYAML,
		"rel":    rel,
		// include is another file in the same place, filled in with the same data.
		"include": func(other string) (string, error) {
			text, err := Fill(files, other, data)

			return string(text), err
		},
	}).Parse(string(text))
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return nil, err
	}

	return b.Bytes(), nil
}

// Must is for files and data that are both Thyra's own, where only a mistake in them can fail.
func Must(text []byte, err error) string {
	if err != nil {
		panic(fmt.Sprintf("one of Thyra's own templates: %v", err))
	}

	return string(text)
}

// Indent moves every line of a text n spaces to the right, except for empty ones.
func Indent(n int, text string) string {
	pad := strings.Repeat(" ", n)

	var b strings.Builder

	for line := range strings.Lines(strings.TrimRight(text, "\n")) {
		if line != "\n" {
			b.WriteString(pad)
		}

		b.WriteString(line)
	}

	return b.String()
}

// toYAML is a value on one line of YAML, with quotes if it needs them.
func toYAML(v any) (string, error) {
	out, err := yaml.Marshal(v)

	return strings.TrimSuffix(string(out), "\n"), err
}

// toJSON is a value as JSON, which is also how YAML writes a list on one line.
func toJSON(v any) (string, error) {
	out, err := json.Marshal(v)

	return string(out), err
}

// list is a list on one line of YAML, for texts that don't need quotes.
func list(items []string) string { return "[" + strings.Join(items, ", ") + "]" }

// rel is the way to a folder in the repository from another one.
func rel(from, to string) (string, error) {
	out, err := filepath.Rel(filepath.FromSlash(from), filepath.FromSlash(to))

	return filepath.ToSlash(out), err
}
