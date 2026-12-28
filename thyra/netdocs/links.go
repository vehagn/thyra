package netdocs

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	netconfig "github.com/siderolabs/talos/pkg/machinery/config/types/network"

	"github.com/vehagn/thyra/thyra/internal/yamldoc"
)

// Links are the documents for links that every machine gets, from common/: bridges, VLANs,
// and where DHCP runs.
type Links []Doc

// ReadLinks reads them, and those in more, which isn't a file there yet.
func ReadLinks(dir string, more []byte) (Links, error) {
	files, err := filepath.Glob(filepath.Join(dir, "common", "*.yaml"))
	if err != nil {
		return nil, err
	}

	docs, err := DecodeLinks(more)

	for _, f := range files {
		data, readErr := os.ReadFile(f)
		if readErr != nil {
			return nil, readErr
		}

		in, decodeErr := DecodeLinks(data)
		if decodeErr != nil {
			return nil, fmt.Errorf("%s: %w", f, decodeErr)
		}

		docs = append(docs, in...)
	}

	return docs, err
}

// DecodeLinks picks those documents out of a file.
func DecodeLinks(data []byte) (docs Links, err error) {
	nodes, err := yamldoc.Nodes(data)

	for _, n := range nodes {
		if d := ReadDoc(n); d.Patch == "" && (d.IsLink() || d.Kind == netconfig.DHCPv4Kind) {
			docs = append(docs, d)
		}
	}

	return docs, err
}

// Find is the document that a link's addresses go into, or nil.
func (docs Links) Find(link string) *Doc {
	for i := range docs {
		if docs[i].Name == link && docs[i].IsLink() {
			return &docs[i]
		}
	}

	return nil
}

// Kind is the kind of that document.
func (docs Links) Kind(link string) string {
	if d := docs.Find(link); d != nil {
		return d.Kind
	}

	return netconfig.LinkKind
}

// DHCP reports whether Talos runs DHCP on a link.
func (docs Links) DHCP(link string) bool {
	return slices.ContainsFunc(docs, func(d Doc) bool { return d.Name == link && d.Kind == netconfig.DHCPv4Kind })
}

// Over is the bridge or bond that a link is part of, which then has its addresses, or else the
// link itself.
func (docs Links) Over(link string) string {
	for _, d := range docs {
		if slices.Contains(d.Links, link) {
			return d.Name
		}
	}

	return link
}

// Under is the link of the machine's own beneath a bridge, a VLAN or both.
func (docs Links) Under(link string) string {
	for range 3 {
		switch d := docs.Find(link); {
		case d == nil:
		case len(d.Links) > 0:
			link = d.Links[0]
		case d.Parent != "":
			link = d.Parent
		}
	}

	return link
}
