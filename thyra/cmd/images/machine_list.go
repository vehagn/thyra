package images

import (
	"bytes"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/vehagn/thyra/thyra/internal/yamldoc"
	"github.com/vehagn/thyra/thyra/modules/flux"
	"github.com/vehagn/thyra/thyra/modules/installer"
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

	files, err := filepath.Glob(w.ClusterDir(render.MachinesFolder, "*.yaml"))
	if err != nil {
		return "", err
	}

	machines := installer.Machines(w.Root, flux.SyncPath(w))
	up := strings.Repeat("../", strings.Count(machines, "/"))
	list := []string{}

	for _, f := range files {
		list = append(list, up+path.Join(filepath.ToSlash(w.Path()), render.MachinesFolder, filepath.Base(f)))
	}

	classes, err := filepath.Glob(w.ClusterDir(render.ClassesFolder, "*", render.ClassFile))
	if err != nil {
		return "", err
	}

	for _, f := range classes {
		class := filepath.Base(filepath.Dir(f))
		list = append(list, render.BuildClass(class)+"="+up+path.Join(filepath.ToSlash(w.Path()), render.ClassesFolder, class, render.ClassFile))
	}

	type generator struct {
		Name  string   `yaml:"name"`
		Files []string `yaml:"files"`
	}

	body, err := yamldoc.Marshal(struct {
		APIVersion string      `yaml:"apiVersion"`
		Kind       string      `yaml:"kind"`
		Generators []generator `yaml:"configMapGenerator"`
	}{"kustomize.config.k8s.io/v1beta1", "Kustomization", []generator{{"machines", list}}})
	if err != nil {
		return "", err
	}

	data := append([]byte("# The machines and their classes, some of which may have extensions of their own. Thyra writes this list\n"+
		"# each time it commits a machine. If you add or remove one by hand, change it here too.\n"), body...)
	data = bytes.Replace(data, []byte("\nconfigMapGenerator:"), []byte("\n\nconfigMapGenerator:"), 1)
	file := filepath.Join(w.Root, machines)

	if old, err := os.ReadFile(file); err == nil && bytes.Equal(old, data) {
		return machines, nil
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}

	return machines, os.WriteFile(file, data, 0o644)
}

// unlisted are the classes that have a Class which the build in the cluster doesn't get, since it was written
// by hand.
func unlisted(w *workspace.Workspace) []string {
	files, _ := filepath.Glob(w.ClusterDir(render.ClassesFolder, "*", render.ClassFile))
	list, _ := os.ReadFile(filepath.Join(w.Root, installer.Machines(w.Root, flux.SyncPath(w))))

	var out []string

	for _, f := range files {
		if class := filepath.Base(filepath.Dir(f)); !bytes.Contains(list, []byte(render.BuildClass(class)+"=")) {
			out = append(out, class)
		}
	}

	return out
}
