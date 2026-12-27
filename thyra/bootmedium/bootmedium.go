// Package bootmedium is what Thyra adds to Talos's boot ISO, so that a machine that always starts
// from it goes on to its disk by itself (see chooser).
package bootmedium

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

//go:generate env CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w" -o bin/chooser-amd64 ./chooser
//go:generate env CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags "-s -w" -o bin/chooser-arm64 ./chooser

//go:embed all:bin
var bin embed.FS

// KernelArg has the kernel start the chooser, which then starts Talos.
const KernelArg = "rdinit=/thyra/init"

// ErrNotBuilt: this Thyra was compiled without go generate.
var ErrNotBuilt = errors.New("this Thyra was built without the part that goes on boot media. Build it with just thyra install, or run go generate ./bootmedium first")

// Ready reports whether this Thyra has the chooser for an architecture.
func Ready(arch string) error {
	if _, err := fs.Stat(bin, "bin/chooser-"+arch); err != nil {
		return ErrNotBuilt
	}

	return nil
}

// Initramfs is an archive with the chooser and what it has to know. The kernel unpacks one that
// comes before Talos's own.
func Initramfs(arch string, c *protocol.Config) ([]byte, error) {
	chooser, err := bin.ReadFile("bin/chooser-" + arch)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotBuilt
	}

	if err != nil {
		return nil, err
	}

	conf, err := json.Marshal(c)
	if err != nil {
		return nil, err
	}

	var b bytes.Buffer

	for i, f := range []struct {
		name string
		mode int
		data []byte
	}{
		{"thyra", 0o040755, nil},
		{"thyra/init", 0o100755, chooser},
		{"thyra/boot.json", 0o100600, conf},
		{"TRAILER!!!", 0, nil},
	} {
		entry(&b, i+1, f.name, f.mode, f.data)
	}

	return b.Bytes(), nil
}

// entry adds a file to a cpio archive, in the format that the kernel takes (newc).
func entry(b *bytes.Buffer, inode int, name string, mode int, data []byte) {
	fmt.Fprintf(b, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x",
		inode, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0)
	b.WriteString(name + "\x00")
	pad(b)
	b.Write(data)
	pad(b)
}

func pad(b *bytes.Buffer) {
	for b.Len()%4 != 0 {
		b.WriteByte(0)
	}
}
