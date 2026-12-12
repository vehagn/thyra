// Package scaffold is the starting point of a cluster repository that thyra bootstrap
// (or thyra init) writes: the folder with cluster.yaml and the Talos documents, and,
// with Flux, the Flux Operator's documents and the folder Flux syncs.
//
// Files ending in .tmpl are text/template with [[ ]] delimiters, so that Thyra's own
// ${VARIABLES} and Go templates in the documents pass through.
package scaffold

import (
	"bytes"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"text/template"
)

//go:embed files
var files embed.FS

// FluxOperatorVersion is the Flux Operator release the Talos documents install.
// renovate: datasource=github-releases depName=controlplaneio-fluxcd/flux-operator
const FluxOperatorVersion = "v0.65.0"

// Values fill in the templates.
type Values struct {
	// Name is the cluster's name.
	Name string
	// Endpoint is the Kubernetes API; empty until the first machine enrols.
	Endpoint     string
	TalosVersion string
	Arch         string
	// EnrolmentURL is where machines reach Thyra from their boot media.
	EnrolmentURL string
	Installer    string
	SecureBoot   bool
	// TalosPath is the folder in the repository with cluster.yaml.
	TalosPath string
	// Flux, when set, adds the Flux Operator and a FluxInstance.
	Flux *Flux
}

// Flux is the FluxInstance's sync.
type Flux struct {
	OperatorVersion string
	// URL Flux fetches the repository from.
	URL    string
	Branch string
	// Path Flux syncs, e.g. clusters/<name>.
	Path string
	// PullSecret names the Secret in flux-system with read access to a private repository.
	PullSecret string
}

// Write writes the scaffold into the checkout root: talos/ under v.TalosPath and, with
// Flux, flux/clusters/ under v.Flux.Path. A file that exists is left as it is. It
// returns the files it wrote, relative to root.
func Write(root string, v Values) ([]string, error) {
	if v.TalosPath == "" {
		return nil, errors.New("scaffold: no TalosPath")
	}

	trees := map[string]string{"files/talos": v.TalosPath}

	if v.Flux != nil {
		if v.Flux.OperatorVersion == "" {
			v.Flux.OperatorVersion = FluxOperatorVersion
		}

		trees["files/flux/talos"] = v.TalosPath
		trees["files/flux/clusters"] = v.Flux.Path
	}

	var written []string

	for _, src := range []string{"files/talos", "files/flux/talos", "files/flux/clusters"} {
		dest, ok := trees[src]
		if !ok {
			continue
		}

		err := fs.WalkDir(files, src, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}

			rel := strings.TrimPrefix(p, src+"/")
			out := path.Join(dest, strings.TrimSuffix(rel, ".tmpl"))

			data, err := files.ReadFile(p)
			if err != nil {
				return err
			}

			if strings.HasSuffix(p, ".tmpl") {
				if data, err = execute(p, data, v); err != nil {
					return err
				}
			}

			ok, err := writeNew(filepath.Join(root, filepath.FromSlash(out)), data)
			if ok {
				written = append(written, out)
			}

			return err
		})
		if err != nil {
			return written, err
		}
	}

	return written, nil
}

func execute(name string, data []byte, v Values) ([]byte, error) {
	t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").Parse(string(data))
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer
	if err := t.Execute(&b, v); err != nil {
		return nil, fmt.Errorf("scaffold %s: %w", name, err)
	}

	return b.Bytes(), nil
}

// writeNew writes a file unless it exists, and reports whether it wrote it.
func writeNew(file string, data []byte) (bool, error) {
	if _, err := os.Lstat(file); err == nil {
		return false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return false, err
	}

	return true, os.WriteFile(file, data, 0o644)
}
