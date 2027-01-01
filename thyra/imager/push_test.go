package imager

import (
	"io"
	"log"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

// tarball is what the imager writes for an architecture, with the digest of the image in it.
func tarball(t *testing.T, arch string) (file, digest string) {
	t.Helper()

	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}

	c, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}

	c = c.DeepCopy()
	c.OS, c.Architecture = "linux", arch

	if img, err = mutate.ConfigFile(img, c); err != nil {
		t.Fatal(err)
	}

	file = filepath.Join(t.TempDir(), "installer-"+arch+".tar")
	if err := crane.Save(img, "installer", file); err != nil {
		t.Fatal(err)
	}

	// Saving compresses nothing anew, so the image keeps its digest.
	saved, err := crane.Load(file)
	if err != nil {
		t.Fatal(err)
	}

	d, err := saved.Digest()
	if err != nil {
		t.Fatal(err)
	}

	return file, d.String()
}

func TestPush(t *testing.T) {
	srv := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()

	ctx := t.Context()
	repo := strings.TrimPrefix(srv.URL, "http://") + "/installer/abc"
	ref := repo + ":v1"

	// has checks which architectures ref is for, and that a machine of each pulls its own image.
	has := func(digest string, want map[string]string) {
		t.Helper()

		got, err := Architectures(ctx, ref)
		if err != nil || len(got) != len(want) || !slices.IsSorted(got) {
			t.Errorf("it's for %v, %v, want %v", got, err, want)
		}

		for arch, d := range want {
			if got, err := crane.Digest(ref, crane.WithPlatform(&v1.Platform{OS: "linux", Architecture: arch})); err != nil || got != d {
				t.Errorf("a machine with %s pulls %s, %v, want %s", arch, got, err, d)
			}
		}

		if got, err := Digest(ctx, ref); err != nil || got != repo+"@"+digest {
			t.Errorf("we sign %s, and the registry has %s, %v", digest, got, err)
		}
	}

	if got, err := Architectures(ctx, ref); err != nil || len(got) > 0 {
		t.Fatalf("before it's there, it's for %v, %v", got, err)
	}

	amd, amdDigest := tarball(t, "amd64")
	arm, armDigest := tarball(t, "arm64")

	// For one architecture, it's a plain image.
	one, err := Push(ctx, []string{amd}, ref, "")
	if err != nil {
		t.Fatal(err)
	}

	if one != amdDigest {
		t.Errorf("it's %s, want %s", one, amdDigest)
	}

	has(one, map[string]string{"amd64": amdDigest})

	// Another one joins it, by the digest of what was there.
	both, err := Push(ctx, []string{arm}, ref, repo+"@"+one)
	if err != nil {
		t.Fatal(err)
	}

	has(both, map[string]string{"amd64": amdDigest, "arm64": armDigest})

	// One that's built again takes the place of the old one, and the other stays.
	arm2, arm2Digest := tarball(t, "arm64")

	again, err := Push(ctx, []string{arm2}, ref, repo+"@"+both)
	if err != nil {
		t.Fatal(err)
	}

	has(again, map[string]string{"amd64": amdDigest, "arm64": arm2Digest})

	// Both at once come out the same, in whichever order.
	if same, err := Push(ctx, []string{arm2, amd}, ref, ""); err != nil || same != again {
		t.Errorf("both at once are %s, %v, want %s", same, err, again)
	}
}
