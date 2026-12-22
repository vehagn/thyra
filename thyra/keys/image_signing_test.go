package keys

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEnsureImageSigningKey(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "image-signing")

	key, made, err := EnsureImageSigningKey(dir)
	if err != nil || !made {
		t.Fatalf("made %v: %v", made, err)
	}

	if st, err := os.Stat(filepath.Join(dir, ImageSigningKey)); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the key is for its owner only: %v %v", st, err)
	}

	pub, err := os.ReadFile(filepath.Join(dir, ImageSigningPub))
	if err != nil {
		t.Fatal(err)
	}

	// A restored backup may have the key alone.
	if err := os.Remove(filepath.Join(dir, ImageSigningPub)); err != nil {
		t.Fatal(err)
	}

	again, made, err := EnsureImageSigningKey(dir)
	if err != nil || made || !again.Equal(key) {
		t.Errorf("want the same key again (made %v): %v", made, err)
	}

	if got, _ := os.ReadFile(filepath.Join(dir, ImageSigningPub)); string(got) != string(pub) {
		t.Errorf("the public key: %s, want %s", got, pub)
	}

	// A key that can't be read is an error, never replaced.
	if err := os.WriteFile(filepath.Join(dir, ImageSigningKey), []byte("not a key"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, _, err := EnsureImageSigningKey(dir); err == nil {
		t.Error("a broken key passed")
	}
}
