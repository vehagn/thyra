package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/vehagn/thyra/thyra/render"
	"go.yaml.in/yaml/v4"
)

// vault holds the cluster's secrets bundle while it is lent to a running Thyra. It lives
// in memory only and is dropped at the deadline or on lock, whichever comes first.
type vault struct {
	mu     sync.Mutex
	bundle *secrets.Bundle
	// docs are the secret documents lent with it: registry logins.
	docs  []render.Document
	until time.Time
	// lends counts unlocks, so a failed rollout is retried after the next one.
	lends int
	now   func() time.Time
}

// Unlock is the vault's state, as GET /v1/unlock reports it.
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

func (v *vault) lock() {
	v.mu.Lock()
	defer v.mu.Unlock()

	v.bundle, v.docs, v.until = nil, nil, time.Time{}
}

func (v *vault) status() Unlock {
	_, until, _, ok := v.get()

	return Unlock{Unlocked: ok, Until: until}
}

// parseBundle reads a secrets bundle as talosctl gen secrets writes it, and checks it has
// the two CAs a sync mints from.
func parseBundle(data []byte) (*secrets.Bundle, error) {
	b, _, err := parseLend(data)

	return b, err
}

// parseLend reads what thyra unlock lends: the bundle, then any secret documents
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

// lendBody is what thyra unlock sends: the bundle, and the secret documents from the
// file at docsFile (none if it is empty or missing).
func lendBody(bundleFile, docsFile string) ([]byte, error) {
	data, err := os.ReadFile(bundleFile)
	if err != nil {
		return nil, err
	}

	if docsFile == "" {
		return data, nil
	}

	docs, err := os.ReadFile(docsFile)
	if errors.Is(err, os.ErrNotExist) {
		return data, nil
	}

	if err != nil {
		return nil, err
	}

	defer clear(docs)

	if _, err := render.ParseSecretDocuments(docsFile, docs); err != nil {
		return nil, err
	}

	return append(append(data, []byte("\n---\n")...), docs...), nil
}

// handleUnlock lends the bundle: PUT /v1/unlock?ttl=2h with the bundle as the body.
func (s *Server) handleUnlock(w http.ResponseWriter, r *http.Request) {
	if s.vault == nil || s.watch == nil {
		http.Error(w, "not following a repository (THYRA_REPO)", http.StatusNotFound)

		return
	}

	ttl := s.defaultTTL

	if v := r.URL.Query().Get("ttl"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > s.maxTTL {
			http.Error(w, fmt.Sprintf("ttl must be a duration up to %s", s.maxTTL), http.StatusBadRequest)

			return
		}

		ttl = d
	}

	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "body too large", http.StatusRequestEntityTooLarge)

		return
	}

	b, docs, err := parseLend(data)
	clear(data)

	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	u := s.vault.lend(b, docs, ttl)
	s.log.Info("unlocked: the secrets bundle is lent", "until", u.Until, "remote", remoteIP(r))
	s.watch.poke()

	writeJSON(w, http.StatusOK, u)
}

// handleLock takes the bundle back, and drops configs approved from git while it was lent.
func (s *Server) handleLock(w http.ResponseWriter, r *http.Request) {
	if s.vault == nil || s.watch == nil {
		http.Error(w, "not following a repository (THYRA_REPO)", http.StatusNotFound)

		return
	}

	s.vault.lock()
	s.watch.revokeApprovals()
	s.log.Info("locked", "remote", remoteIP(r))

	writeJSON(w, http.StatusOK, s.vault.status())
}

func (s *Server) handleUnlockStatus(w http.ResponseWriter, _ *http.Request) {
	if s.vault == nil {
		http.Error(w, "not following a repository (THYRA_REPO)", http.StatusNotFound)

		return
	}

	writeJSON(w, http.StatusOK, s.vault.status())
}

// cmdUnlock lends the secrets bundle to a running Thyra; cmdLock takes it back.
func cmdUnlock(args []string) error {
	fs := flag.NewFlagSet("unlock", flag.ExitOnError)
	newClient := clientFlags(fs)
	secretsFile := fs.String("secrets", env("THYRA_SECRETS", ""), "the cluster's Talos secrets bundle (THYRA_SECRETS)")
	registryAuth := registryAuthFlag(fs)
	ttl := fs.Duration("ttl", 2*time.Hour, "how long Thyra may keep it")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	if *secretsFile == "" {
		return errors.New("set --secrets (THYRA_SECRETS) (in a cluster repository .thyra/ has it: cd into one, or thyra init)")
	}

	data, err := lendBody(*secretsFile, *registryAuth)
	if err != nil {
		return err
	}

	defer clear(data)

	if _, _, err := parseLend(data); err != nil {
		return err
	}

	c, err := newClient()
	if err != nil {
		return err
	}

	body, err := c.do(http.MethodPut, "/v1/unlock?ttl="+url.QueryEscape(ttl.String()), bytes.NewReader(data))
	if err != nil {
		return err
	}

	return printUnlock(body)
}

func cmdLock(args []string) error {
	fs := flag.NewFlagSet("lock", flag.ExitOnError)
	newClient := clientFlags(fs)

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	c, err := newClient()
	if err != nil {
		return err
	}

	body, err := c.do(http.MethodDelete, "/v1/unlock", nil)
	if err != nil {
		return err
	}

	return printUnlock(body)
}

func printUnlock(body []byte) error {
	var u Unlock
	if err := json.Unmarshal(body, &u); err != nil {
		return err
	}

	if u.Unlocked {
		fmt.Printf("unlocked until %s\n", u.Until.Local().Format(time.DateTime))
	} else {
		fmt.Println("locked")
	}

	return nil
}
