package bootstrap

import (
	"embed"

	"github.com/vehagn/thyra/thyra/internal/templates"
)

// files are the Talos documents that we write once we know a machine's hardware, and what you want from it.
//
//go:embed files
var files embed.FS

// document is one of them, filled in.
func document(file string, data any) string {
	return templates.Must(templates.Fill(files, "files/"+file, data))
}

// dropDoc is a patch that takes out a document that comes from common/. Without one there it does
// nothing.
func dropDoc(kind, name string) string {
	return document("drop.yaml.tmpl", struct{ Kind, Name string }{kind, name})
}

// aliasDoc is the document that gives the link that matches a name.
func aliasDoc(name, match string) string {
	return document("link-alias.yaml.tmpl", struct{ Name, Match string }{name, match})
}

// installDoc is the document that picks the disk to install on.
func installDoc(match string) string {
	return document("install.yaml.tmpl", struct{ Match string }{match})
}

// talosVolumeDoc is the document that says how much of its disk Talos gets.
func talosVolumeDoc(about, size string) string {
	return document("talos-volume.yaml.tmpl", struct{ About, Size string }{about, size})
}
