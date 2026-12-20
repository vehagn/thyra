package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/vehagn/thyra/thyra/render"
	"go.yaml.in/yaml/v4"
)

// vault holds the cluster's secrets bundle while thyra serve runs with it. It lives in
// memory only and is dropped at the deadline (serve --hold) or when serve stops.
type vault struct {
	mu     sync.Mutex
	bundle *secrets.Bundle
	// docs are the secret documents lent with it: registry logins.
	docs  []render.Document
	until time.Time
	// lends counts lends, so a failed rollout is retried after the next one.
	lends int
	now   func() time.Time
}

// Unlock is the vault's state.
type Unlock struct {
	Unlocked bool      `json:"unlocked"`
	Until    time.Time `json:"until,omitzero"`
}

func newVault() *vault { return &vault{now: time.Now} }

func (v *vault) lend(b *secrets.Bundle, docs []render.Document, ttl time.Duration) Unlock {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.bundle, v.docs, v.until = b, docs, v.now().Add(ttl)
	v.lends++

	return Unlock{Unlocked: true, Until: v.until}
}

// get returns the bundle if it is lent and not yet due back.
func (v *vault) get() (*secrets.Bundle, time.Time, int, bool) {
	b, _, until, lends, ok := v.getAll()

	return b, until, lends, ok
}

// getAll is get, with the secret documents lent with the bundle.
func (v *vault) getAll() (*secrets.Bundle, []render.Document, time.Time, int, bool) {
	if v == nil {
		return nil, nil, time.Time{}, 0, false
	}

	v.mu.Lock()
	defer v.mu.Unlock()

	if v.bundle != nil && !v.now().Before(v.until) {
		v.bundle, v.docs, v.until = nil, nil, time.Time{}
	}

	return v.bundle, v.docs, v.until, v.lends, v.bundle != nil
}

// parseBundle reads a secrets bundle as talosctl gen secrets writes it, and checks it has
// the two CAs a sync mints from.
func parseBundle(data []byte) (*secrets.Bundle, error) {
	b, _, err := parseLend(data)

	return b, err
}

// parseLend reads what thyra serve holds: the bundle, then any secret documents
// (render.SecretKinds, from .thyra/registry-auth.yaml) as more YAML documents.
func parseLend(data []byte) (*secrets.Bundle, []render.Document, error) {
	b := &secrets.Bundle{Clock: secrets.NewClock()}

	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(b); err != nil {
		return nil, nil, fmt.Errorf("not a secrets bundle: %w", err)
	}

	if b.Certs == nil || b.Certs.OS == nil || b.Certs.K8s == nil {
		return nil, nil, errors.New("not a secrets bundle: the Talos and Kubernetes CAs are missing")
	}

	var rest bytes.Buffer

	for {
		var node yaml.Node

		err := dec.Decode(&node)
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, nil, fmt.Errorf("after the secrets bundle: %w", err)
		}

		out, err := yaml.Marshal(&node)
		if err != nil {
			return nil, nil, err
		}

		rest.WriteString("---\n")
		rest.Write(out)
	}

	docs, err := render.ParseSecretDocuments("lent documents", rest.Bytes())
	clear(rest.Bytes())

	return b, docs, err
}

// lendBody is what thyra serve holds, as one YAML stream: the bundle, and the secret documents from the
// file at docsFile (none if it is empty or missing).
func lendBody(bundleFile, docsFile string) ([]byte, error) {
	data, err := os.ReadFile(bundleFile)
	if err != nil {
		return nil, err
	}

	docs, err := registryAuthDocs(docsFile)
	if err != nil {
		return nil, err
	}

	defer clear(docs)

	if len(docs) == 0 {
		return data, nil
	}

	if _, err := render.ParseSecretDocuments("registry logins", docs); err != nil {
		return nil, err
	}

	return append(append(data, '\n'), docs...), nil
}

// loadLend reads what thyra serve holds: the bundle, and the registry logins that go with
// it.
func loadLend(bundleFile, docsFile string) (*secrets.Bundle, []render.Document, error) {
	data, err := lendBody(bundleFile, docsFile)
	if err != nil {
		return nil, nil, err
	}

	defer clear(data)

	return parseLend(data)
}
