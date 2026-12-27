package imager

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return k
}

// pushRandom pushes an image of random bytes and returns its digest.
func pushRandom(t *testing.T, ref string) string {
	t.Helper()

	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}

	if err := crane.Push(img, ref, crane.Insecure); err != nil {
		t.Fatal(err)
	}

	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}

	return d.String()
}

func TestSign(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()

	repo := strings.TrimPrefix(srv.URL, "http://") + "/heimdallos/installer/abc"
	ref := repo + ":v1"
	ctx := t.Context()
	mine, theirs := newKey(t), newKey(t)

	signed := func(ref string, k *ecdsa.PrivateKey) bool {
		t.Helper()

		ok, err := Signed(ctx, ref, &k.PublicKey)
		if err != nil {
			t.Fatal(err)
		}

		return ok
	}

	digest := pushRandom(t, ref)

	if signed(ref, mine) {
		t.Error("signed before it was")
	}

	// Two keys, and one of them twice: both signatures are there, each once.
	for _, k := range []*ecdsa.PrivateKey{theirs, mine, mine} {
		if _, err := Sign(ctx, ref, k); err != nil {
			t.Fatal(err)
		}
	}

	if !signed(ref, mine) || !signed(repo+"@"+digest, mine) || !signed(ref, theirs) {
		t.Error("want both signatures, by tag and by digest")
	}

	if signed(ref, newKey(t)) {
		t.Error("signed by a key that never did")
	}

	tag := repo + ":" + strings.Replace(digest, ":", "-", 1) + ".sig"

	sigs, err := crane.Pull(tag, crane.Insecure)
	if err != nil {
		t.Fatal(err)
	}

	if l, _ := sigs.Layers(); len(l) != 2 {
		t.Errorf("%d signatures, want 2", len(l))
	}

	// Another image under the same tag isn't signed, not even with the first one's
	// signature put beside it.
	other := pushRandom(t, ref)
	if signed(ref, mine) {
		t.Error("the tag moved to another image, which nobody signed")
	}

	if err := crane.Push(sigs, repo+":"+strings.Replace(other, ":", "-", 1)+".sig", crane.Insecure); err != nil {
		t.Fatal(err)
	}

	if signed(ref, mine) {
		t.Error("the first image's signature passed for the other's")
	}

	// By digest, the image is the one named, wherever the tag is now.
	third := pushRandom(t, ref)
	if signed, err := Sign(ctx, repo+"@"+digest, mine); err != nil || signed != digest {
		t.Fatal(err)
	}

	if signed(repo+"@"+third, mine) {
		t.Error("signed what the tag names instead of the digest")
	}
}
