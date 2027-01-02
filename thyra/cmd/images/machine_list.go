package images

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/vehagn/thyra/thyra/internal/templates"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/installerbuilder"
	"github.com/vehagn/thyra/thyra/render"
	"github.com/vehagn/thyra/thyra/workspace"
)

// WriteMachineList tells the build in the cluster which files the machines and their classes are in, since
// kustomize has to have each by its name. It returns the file with the list, or nothing if the cluster builds no
// installers.
func WriteMachineList(w *workspace.Workspace) (string, error) {
	if !ClusterBuilds(w) {
		return "", nil
	}

	machines, err := filepath.Glob(w.ClusterDir(render.MachinesFolder, "*.yaml"))
	if err != nil {
		return "", err
	}

	out := installerbuilder.Machines(flux.SyncPath(w))
	folder := strings.Repeat("../", strings.Count(out, "/")) + filepath.ToSlash(w.Path())

	var list []string

	for _, f := range machines {
		list = append(list, path.Join(folder, render.MachinesFolder, filepath.Base(f)))
	}

	for _, class := range classesWithFile(w) {
		list = append(list, render.BuildClass(class)+"="+path.Join(folder, render.ClassesFolder, class, render.ClassFile))
	}

	data, err := templates.Fill(files, "files/machines.yaml.tmpl", list)
	if err != nil {
		return "", err
	}

	file := filepath.Join(w.Root, out)

	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return out, nil
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}

	return out, os.WriteFile(file, data, 0o644)
}

// unlisted are the classes that have a Class which the build in the cluster doesn't get, since it was written
// by hand.
func unlisted(w *workspace.Workspace) []string {
	list, _ := os.ReadFile(filepath.Join(w.Root, installerbuilder.Machines(flux.SyncPath(w))))

	return slices.DeleteFunc(classesWithFile(w), func(class string) bool { return bytes.Contains(list, []byte(render.BuildClass(class)+"=")) })
}

// classesWithFile are the classes that have a Class, and not only Talos documents.
func classesWithFile(w *workspace.Workspace) []string {
	files, _ := filepath.Glob(w.ClusterDir(render.ClassesFolder, "*", render.ClassFile))

	classes := make([]string, len(files))
	for i, f := range files {
		classes[i] = filepath.Base(filepath.Dir(f))
	}

	return classes
}
