package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/vehagn/thyra/thyra/state"
)

// handleState takes a state folder from another Thyra: PUT /v1/state with a
// state.Export. A Thyra that has applied a commit already refuses unless ?force=true.
func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if s.watch == nil {
		http.Error(w, "not following a repository (THYRA_REPO)", http.StatusNotFound)

		return
	}

	var e state.Export
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<20)).Decode(&e); err != nil || e.State == nil {
		http.Error(w, "want a state export as JSON", http.StatusBadRequest)

		return
	}

	dir := s.watch.planner.State

	unlock, err := dir.Lock()
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)

		return
	}
	defer unlock()

	cur, err := dir.Load()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)

		return
	}

	if cur.Applied != nil && r.URL.Query().Get("force") != "true" {
		http.Error(w, fmt.Sprintf("this Thyra has applied %s already; force=true replaces its state", cur.Applied.Commit), http.StatusConflict)

		return
	}

	if err := dir.Import(&e); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)

		return
	}

	var applied string
	if e.State.Applied != nil {
		applied = e.State.Applied.Commit
	}

	s.log.Info("took over the state of another Thyra", "applied", applied, "machines", len(e.State.Machines), "remote", remoteIP(r))
	s.watch.poke()

	writeJSON(w, http.StatusOK, map[string]any{"applied": applied, "machines": len(e.State.Machines)})
}

// cmdHandover moves this state folder to another Thyra, usually the one Flux runs in the
// cluster, and marks it handed over so syncs from here stop.
func cmdHandover(args []string) error {
	fs := flag.NewFlagSet("handover", flag.ExitOnError)
	newClient := clientFlags(fs)
	stateDir := fs.String("state-dir", env("THYRA_STATE_DIR", ""), "this Thyra's state folder (THYRA_STATE_DIR)")
	connect := fs.String("connect", "", "host:port to connect to instead of the URL's, while DNS still points here")
	force := fs.Bool("force", false, "replace the other Thyra's state, or hand over again")

	if _, err := parseArgs(fs, args); err != nil {
		return err
	}

	dir, err := state.Open(*stateDir)
	if err != nil {
		return err
	}

	unlock, err := dir.Lock()
	if err != nil {
		return err
	}
	defer unlock()

	e, err := dir.Export()
	if err != nil {
		return err
	}

	switch {
	case e.State.HandedOver != nil && !*force:
		return fmt.Errorf("handed over to %s already (--force to do it again)", e.State.HandedOver.To)
	case e.State.Applied == nil && !*force:
		return errors.New("nothing applied yet, so nothing to hand over (--force to send it anyway)")
	}

	c, err := newClient()
	if err != nil {
		return err
	}

	if *connect != "" {
		dialer := &net.Dialer{Timeout: 10 * time.Second}
		// Keep the transport's TLS settings (THYRA_CA_CERT); only where it dials changes.
		transport := c.http.Transport.(*http.Transport).Clone()
		transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, *connect)
		}
		c.http.Transport = transport
	}

	body, err := json.Marshal(e)
	if err != nil {
		return err
	}

	path := "/v1/state"
	if *force {
		path += "?force=true"
	}

	if _, err := c.do(http.MethodPut, path, bytes.NewReader(body)); err != nil {
		return err
	}

	st := e.State
	st.HandedOver = &state.HandedOver{To: c.base, At: time.Now().UTC()}

	if err := dir.Save(st); err != nil {
		return fmt.Errorf("handed over, but marking it here failed (don't sync from here): %w", err)
	}

	fmt.Printf("Handed over to %s: it owns the cluster now. Syncs from this state folder are refused.\n", c.base)
	fmt.Println("Next: point the Thyra DNS name at it, lend it the bundle (thyra unlock), and stop the local Thyra.")

	return nil
}
