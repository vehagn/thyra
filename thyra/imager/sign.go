package imager

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// A cosign signature is an image of its own beside the one it signs, tagged
// sha256-<digest>.sig: each layer is a signed statement of the image's digest, with the
// signature in an annotation. It is cosign's first format, which cosign, zot, Talos, Flux
// and the rest all read; writing it takes no more than this, where cosign's libraries
// would be most of thyra.
const (
	signatureMediaType  = types.MediaType("application/vnd.dev.cosign.simplesigning.v1+json")
	signatureAnnotation = "dev.cosignproject.cosign/signature"
	// maxStatement is far more than a signed statement takes.
	maxStatement = 64 << 10
)

// statement is what a cosign signature signs.
type statement struct {
	Critical struct {
		Identity struct {
			Reference string `json:"docker-reference"`
		} `json:"identity"`
		Image struct {
			Digest string `json:"docker-manifest-digest"`
		} `json:"image"`
		Type string `json:"type"`
	} `json:"critical"`
	Optional map[string]any `json:"optional"`
}

// Sign signs the image ref names, as its registry has it now, with key, and pushes the
// signature beside it. Signatures others made of the same image stay. A ref with a digest is
// that image, whatever its tag has become.
func Sign(ctx context.Context, ref string, key *ecdsa.PrivateKey, extra ...crane.Option) error {
	opts := signOptions(ctx, ref, extra)

	image, err := digestOf(ref, opts)
	if err != nil {
		return err
	}

	var st statement

	st.Critical.Identity.Reference = image.Context().Name()
	st.Critical.Image.Digest = image.DigestStr()
	st.Critical.Type = "cosign container image signature"

	payload, err := json.Marshal(st)
	if err != nil {
		return err
	}

	sum := sha256.Sum256(payload)

	sig, err := ecdsa.SignASN1(rand.Reader, key, sum[:])
	if err != nil {
		return err
	}

	// The others' first, then this one. An earlier signature by the same key makes way for
	// it: zot checks a signature against its keys only when a new one comes in, and it may
	// have learnt the key since.
	layers, err := signatures(image, opts)
	if err != nil {
		return err
	}

	layers = slices.DeleteFunc(layers, func(l signature) bool { return l.by(&key.PublicKey, image) })
	layers = append(layers, signature{payload: payload, annotations: map[string]string{
		signatureAnnotation: base64.StdEncoding.EncodeToString(sig),
	}})

	sigs := mutate.ConfigMediaType(mutate.MediaType(empty.Image, types.OCIManifestSchema1), types.OCIConfigJSON)

	for _, l := range layers {
		if sigs, err = mutate.Append(sigs, mutate.Addendum{
			Layer: static.NewLayer(l.payload, signatureMediaType), Annotations: l.annotations,
		}); err != nil {
			return err
		}
	}

	return crane.Push(sigs, signatureTag(image), opts...)
}

// Signed reports whether the image ref names has a signature by pub in its registry.
func Signed(ctx context.Context, ref string, pub *ecdsa.PublicKey, extra ...crane.Option) (bool, error) {
	opts := signOptions(ctx, ref, extra)

	image, err := digestOf(ref, opts)
	if err != nil {
		return false, err
	}

	sigs, err := signatures(image, opts)

	return slices.ContainsFunc(sigs, func(l signature) bool { return l.by(pub, image) }), err
}

func signOptions(ctx context.Context, ref string, extra []crane.Option) []crane.Option {
	opts := append([]crane.Option{crane.WithContext(ctx)}, extra...)
	if Insecure(ref) {
		opts = append(opts, crane.Insecure)
	}

	return opts
}

// digestOf is ref by its digest: the one it has, or the one its registry gives its tag.
func digestOf(ref string, opts []crane.Option) (name.Digest, error) {
	o := crane.GetOptions(opts...)

	r, err := name.ParseReference(ref, o.Name...)
	if err != nil {
		return name.Digest{}, err
	}

	if d, ok := r.(name.Digest); ok {
		return d, nil
	}

	digest, err := crane.Digest(ref, opts...)
	if err != nil {
		return name.Digest{}, err
	}

	return r.Context().Digest(digest), nil
}

// signatureTag is where an image's signatures are.
func signatureTag(image name.Digest) string {
	return image.Context().Name() + ":" + strings.ReplaceAll(image.DigestStr(), ":", "-") + ".sig"
}

// signature is one layer of an image's signatures.
type signature struct {
	payload     []byte
	annotations map[string]string
}

// by reports whether the signature is pub's, of image.
func (s signature) by(pub *ecdsa.PublicKey, image name.Digest) bool {
	sig, err := base64.StdEncoding.DecodeString(s.annotations[signatureAnnotation])
	if err != nil {
		return false
	}

	sum := sha256.Sum256(s.payload)
	if !ecdsa.VerifyASN1(pub, sum[:], sig) {
		return false
	}

	var st statement

	return json.Unmarshal(s.payload, &st) == nil && st.Critical.Image.Digest == image.DigestStr()
}

// signatures are an image's signatures, none when it has none.
func signatures(image name.Digest, opts []crane.Option) ([]signature, error) {
	tag := signatureTag(image)

	img, err := crane.Pull(tag, opts...)

	var terr *transport.Error
	if errors.As(err, &terr) && terr.StatusCode == http.StatusNotFound {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	m, err := img.Manifest()
	if err != nil {
		return nil, err
	}

	out := make([]signature, 0, len(m.Layers))

	for _, l := range m.Layers {
		if l.MediaType != signatureMediaType || l.Size > maxStatement {
			return nil, fmt.Errorf("%s: %s of %d bytes isn't a cosign signature", tag, l.MediaType, l.Size)
		}

		layer, err := img.LayerByDigest(l.Digest)
		if err != nil {
			return nil, err
		}

		// As it is in the registry: a statement isn't compressed.
		r, err := layer.Compressed()
		if err != nil {
			return nil, err
		}

		payload, err := io.ReadAll(r)
		r.Close()

		if err != nil {
			return nil, fmt.Errorf("%s: %w", tag, err)
		}

		out = append(out, signature{payload: payload, annotations: l.Annotations})
	}

	return out, nil
}
