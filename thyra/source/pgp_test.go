package source

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	formatcfg "github.com/go-git/go-git/v6/plumbing/format/config"

	"github.com/vehagn/thyra/thyra/internal/gittest"
)

func TestHeadPGP(t *testing.T) {
	for _, format := range []formatcfg.ObjectFormat{formatcfg.SHA1, formatcfg.SHA256} {
		t.Run(string(format), func(t *testing.T) {
			ctx := context.Background()
			key, pub := gittest.NewPGPKey(t, "dev@example.com")
			other, _ := gittest.NewPGPKey(t, "other@example.com")
			sshKey, sshPub := gittest.NewKey(t)

			keys, err := LoadPGPKeys(gittest.PGPKeysFile(t, pub))
			if err != nil {
				t.Fatal(err)
			}

			r := gittest.New(t, format)
			first := r.CommitSigned("first", gittest.PGPSigner{Entity: key}, map[string]string{"machineconfig/a.yaml": "a: 1\n"})

			s := &Source{Repo: r.Dir, Branch: "main", PGPKeys: keys}
			t.Cleanup(func() { s.Close() })

			head, err := s.Head(ctx, "")
			if err != nil {
				t.Fatal(err)
			}

			if head.Hash != first || head.Signer != "dev@example.com" {
				t.Fatalf("head: %+v", head)
			}

			r.CommitSigned("someone else", gittest.PGPSigner{Entity: other}, nil)
			if _, err := s.Head(ctx, first); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "not in the allowed PGP keys") {
				t.Errorf("unknown key: %v", err)
			}

			r.Commit("ssh", sshKey, nil)
			if _, err := s.Head(ctx, first); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no allowed_signers") {
				t.Errorf("SSH signature with only PGP keys: %v", err)
			}

			// With both kinds trusted, both kinds of commit count.
			signers, err := LoadSigners(gittest.SignersFile(t, `ssh@example.com namespaces="git" `+sshPub))
			if err != nil {
				t.Fatal(err)
			}

			s.Signers = signers

			head, err = s.Head(ctx, first)
			if err != nil || head.Signer != "ssh@example.com" {
				t.Fatalf("SSH head with both kinds: %+v, %v", head, err)
			}

			last := r.CommitSigned("pgp again", gittest.PGPSigner{Entity: key}, nil)

			head, err = s.Head(ctx, head.Hash)
			if err != nil || head.Hash != last || head.Signer != "dev@example.com" {
				t.Fatalf("PGP head with both kinds: %+v, %v", head, err)
			}

			// An SSH-only source refuses an OpenPGP signature, with the reason.
			s.PGPKeys = nil
			if _, err := s.Head(ctx, ""); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "no allowed PGP keys") {
				t.Errorf("PGP signature with only SSH keys: %v", err)
			}
		})
	}
}

// git takes the committer time before gpg signs: a signature dated a little later (a
// slow agent, a passphrase prompt) used to be refused as expired.
func TestHeadPGPSignedLater(t *testing.T) {
	key, pub := gittest.NewPGPKey(t, "dev@example.com")

	keys, err := LoadPGPKeys(gittest.PGPKeysFile(t, pub))
	if err != nil {
		t.Fatal(err)
	}

	r := gittest.New(t, formatcfg.SHA1)
	hash := r.CommitSigned("signed after a prompt", gittest.PGPSigner{Entity: key, Later: 30 * time.Second}, map[string]string{"a.yaml": "a: 1\n"})

	s := &Source{Repo: r.Dir, Branch: "main", PGPKeys: keys}
	t.Cleanup(func() { s.Close() })

	head, err := s.Head(context.Background(), "")
	if err != nil || head.Hash != hash {
		t.Fatalf("head: %+v, %v", head, err)
	}
}

// A signature over other bytes than the commit's is refused, even from a trusted key.
func TestHeadPGPTampered(t *testing.T) {
	key, pub := gittest.NewPGPKey(t, "dev@example.com")

	keys, err := ParsePGPKeys([]byte(pub))
	if err != nil {
		t.Fatal(err)
	}

	r := gittest.New(t, formatcfg.SHA1)
	r.CommitSigned("first", wrongBytes{gittest.PGPSigner{Entity: key}}, nil)

	s := &Source{Repo: r.Dir, Branch: "main", PGPKeys: keys}
	t.Cleanup(func() { s.Close() })

	if _, err := s.Head(context.Background(), ""); !errors.Is(err, ErrRefused) || !strings.Contains(err.Error(), "bad signature") {
		t.Errorf("tampered: %v", err)
	}
}

type wrongBytes struct{ gittest.PGPSigner }

func (w wrongBytes) Sign(ctx context.Context, _ io.Reader) ([]byte, error) {
	return w.PGPSigner.Sign(ctx, strings.NewReader("something else"))
}

func TestParsePGPKeys(t *testing.T) {
	_, a := gittest.NewPGPKey(t, "a@example.com")
	_, b := gittest.NewPGPKey(t, "b@example.com")

	keys, err := ParsePGPKeys([]byte("# mine\n" + a + "\n" + b))
	if err != nil || len(keys) != 2 {
		t.Fatalf("two blocks: %d keys, %v", len(keys), err)
	}

	for name, data := range map[string]string{
		"empty":     "",
		"garbage":   "not a key\n",
		"signature": "-----BEGIN PGP SIGNATURE-----\n\nwQ==\n-----END PGP SIGNATURE-----\n",
		"private":   strings.ReplaceAll(a, "PUBLIC KEY", "PRIVATE KEY"),
		"cut short": a[:len(a)/2],
	} {
		if _, err := ParsePGPKeys([]byte(data)); err == nil {
			t.Errorf("%s: should be an error", name)
		}
	}
}
