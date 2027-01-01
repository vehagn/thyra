package imager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// Push pushes the image tarballs that the imager wrote (an installer, for one architecture each) to ref,
// and returns its digest. Several go there as one image, of which each machine pulls the one for its
// architecture. So do those that the image with names already has for other architectures; empty is none.
func Push(ctx context.Context, tarballs []string, ref, with string, extra ...crane.Option) (string, error) {
	opts := registryOptions(ctx, extra)

	images := map[string]v1.Image{} // by architecture

	if with != "" {
		var err error
		if images, err = pull(with, opts); err != nil {
			return "", explain(with, err)
		}
	}

	for _, t := range tarballs {
		img, err := crane.Load(t)
		if err != nil {
			return "", err
		}

		arch, err := archOf(img)
		if err != nil {
			return "", fmt.Errorf("%s: %w", t, err)
		}

		images[arch] = img
	}

	if len(images) == 1 {
		for _, img := range images {
			if err := crane.Push(img, ref, opts...); err != nil {
				return "", explain(ref, err)
			}
		}

		return crane.Digest(ref, opts...)
	}

	index := mutate.IndexMediaType(empty.Index, types.OCIImageIndex)

	for _, a := range slices.Sorted(maps.Keys(images)) {
		index = mutate.AppendManifests(index, mutate.IndexAddendum{
			Add: images[a], Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: a}},
		})
	}

	o := crane.GetOptions(opts...)

	r, err := name.ParseReference(ref, o.Name...)
	if err != nil {
		return "", err
	}

	if err := remote.WriteIndex(r, index, o.Remote...); err != nil {
		return "", explain(ref, err)
	}

	digest, err := index.Digest()

	return digest.String(), err
}

// Architectures are those that the image ref names is for, or none if its registry doesn't have it. An
// error means the registry could not be asked.
func Architectures(ctx context.Context, ref string, extra ...crane.Option) ([]string, error) {
	desc, err := crane.Get(ref, registryOptions(ctx, extra)...)

	var terr *transport.Error
	if errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound {
		return nil, nil
	}

	if err != nil {
		return nil, explain(ref, err)
	}

	if !desc.MediaType.IsIndex() {
		img, err := desc.Image()
		if err != nil {
			return nil, err
		}

		arch, err := archOf(img)
		if err != nil {
			return nil, explain(ref, err)
		}

		return []string{arch}, nil
	}

	_, members, err := indexOf(desc)
	if err != nil {
		return nil, explain(ref, err)
	}

	return slices.Sorted(maps.Keys(members)), nil
}

// pull is the image that ref names, for each of its architectures. Their layers stay in the registry until
// someone reads them.
func pull(ref string, opts []crane.Option) (map[string]v1.Image, error) {
	desc, err := crane.Get(ref, opts...)
	if err != nil {
		return nil, err
	}

	if !desc.MediaType.IsIndex() {
		img, err := desc.Image()
		if err != nil {
			return nil, err
		}

		arch, err := archOf(img)

		return map[string]v1.Image{arch: img}, err
	}

	index, members, err := indexOf(desc)
	if err != nil {
		return nil, err
	}

	images := map[string]v1.Image{}

	for arch, digest := range members {
		if images[arch], err = index.Image(digest); err != nil {
			return nil, err
		}
	}

	return images, nil
}

// indexOf is the index that desc describes, and the images in it by their architecture.
func indexOf(desc *remote.Descriptor) (v1.ImageIndex, map[string]v1.Hash, error) {
	index, err := desc.ImageIndex()
	if err != nil {
		return nil, nil, err
	}

	m, err := index.IndexManifest()
	if err != nil {
		return nil, nil, err
	}

	members := map[string]v1.Hash{}

	for _, d := range m.Manifests {
		// The others are attestations.
		if d.Platform != nil && d.Platform.OS == "linux" && d.MediaType.IsImage() {
			members[d.Platform.Architecture] = d.Digest
		}
	}

	return index, members, nil
}

// archOf is the architecture of an image.
func archOf(img v1.Image) (string, error) {
	c, err := img.ConfigFile()
	if err != nil {
		return "", err
	}

	if c.Architecture == "" {
		return "", errors.New("the image doesn't say which architecture it's for")
	}

	return c.Architecture, nil
}
