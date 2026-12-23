package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"go.yaml.in/yaml/v4"

	"github.com/vehagn/thyra/thyra/render"
)

// heldSecrets is the cluster's secrets bundle while thyra serve holds it, with the secret
// documents (registry logins) that go into every machine's config. It lives in memory
// only and is dropped at the deadline (serve --hold) or when serve stops.
type heldSecrets struct {
	mu     sync.Mutex
	bundle *secrets.Bundle
	docs   []render.Document
	until  time.Time
	now    func() time.Time
}

func newHeldSecrets() *heldSecrets { return &heldSecrets{now: time.Now} }

// hold keeps the bundle and its documents for ttl, and returns when they are dropped.
func (h *heldSecrets) hold(b *secrets.Bundle, docs []render.Document, ttl time.Duration) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.bundle, h.docs, h.until = b, docs, h.now().Add(ttl)

	return h.until
}

// get returns the bundle, its documents and their deadline, if they are held and not yet
// due to be dropped.
func (h *heldSecrets) get() (*secrets.Bundle, []render.Document, time.Time, bool) {
	if h == nil {
		return nil, nil, time.Time{}, false
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.bundle != nil && !h.now().Before(h.until) {
		h.bundle, h.docs, h.until = nil, nil, time.Time{}
	}

	return h.bundle, h.docs, h.until, h.bundle != nil
}

// loadServeSecrets reads what thyra serve holds: the secrets bundle, and the registry
// logins from docsFile and ~/.config/thyra (none if there are no such files).
func loadServeSecrets(bundleFile, docsFile string) (*secrets.Bundle, []render.Document, error) {
	data, err := os.ReadFile(bundleFile)
	if err != nil {
		return nil, nil, err
	}

	defer clear(data)

	b, err := parseBundle(data)
	if err != nil {
		return nil, nil, err
	}

	docs, err := readRegistryAuth(docsFile)
	if err != nil {
		return nil, nil, err
	}

	return b, docs, nil
}

// parseBundle reads a secrets bundle as talosctl gen secrets writes it, and checks it has
// the two CAs a sync mints from.
func parseBundle(data []byte) (*secrets.Bundle, error) {
	b := &secrets.Bundle{Clock: secrets.NewClock()}

	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(b); err != nil {
		return nil, fmt.Errorf("not a secrets bundle: %w", err)
	}

	if b.Certs == nil || b.Certs.OS == nil || b.Certs.K8s == nil {
		return nil, errors.New("not a secrets bundle: the Talos and Kubernetes CAs are missing")
	}

	return b, nil
}
