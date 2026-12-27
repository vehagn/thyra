package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
	"github.com/vehagn/thyra/thyra/ui"
)

// A machine that starts from its boot medium though Talos is installed on it asks what to do
// (bootmedium/chooser). It starts its disk unless we wait for that very machine, to install it. Then
// it stays until you've said whether its disk may be wiped.

// asking is an installed machine that asks what to start.
type asking struct {
	uuid, tokenSHA256, remoteAddr string
	// start is another one each time that the machine starts.
	start    string
	disks    []protocol.Disk
	lastSeen time.Time
	answer   protocol.Answer
}

// askedWithin is how long a machine counts as there after it last asked, which it does every
// second.
const askedWithin = 20 * time.Second

// handleBoot is called by a boot medium with what Talos is installed on.
func (s *Server) handleBoot(w http.ResponseWriter, r *http.Request) {
	var req protocol.Request

	err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&req)
	if err != nil || !uuidPattern.MatchString(req.UUID) || len(req.Token) > 256 || len(req.Start) > 64 || len(req.Disks) > 64 ||
		slices.ContainsFunc(req.Disks, func(d protocol.Disk) bool {
			return d.Name == "" || !labelPattern.MatchString(d.Name+d.Model+d.Serial)
		}) {
		s.log.Warn("couldn't read what a boot medium asks", "remote", hostOf(r.RemoteAddr))
		http.Error(w, "bad request", http.StatusBadRequest)

		return
	}

	answer := s.store.AskBoot(req, hostOf(r.RemoteAddr))
	s.log.Info("an installed machine started from its boot medium", "uuid", req.UUID, "remote", hostOf(r.RemoteAddr), "wiped", req.Wiped, "answer", answer.Do)

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(answer)
}

// Expect has installed machines that wanted picks wait for an answer, by their UUID and token. Without
// it, all of them start their disks.
func (s *Store) Expect(wanted func(uuid, tokenSHA256 string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.wanted = wanted
}

// AskBoot is what an installed machine is to do.
func (s *Store) AskBoot(req protocol.Request, addr string) protocol.Answer {
	s.mu.Lock()
	defer s.mu.Unlock()

	uuid, hash := strings.ToLower(req.UUID), HashToken(req.Token)

	if _, ok := s.startsBy[addr]; ok || len(s.startsBy) < s.maxEntries {
		s.startsBy[addr] = s.now()
	}

	if hash == "" || s.wanted == nil || !s.wanted(uuid, hash) || len(s.asking) >= s.maxEntries {
		return protocol.Answer{Do: protocol.Start}
	}

	key := rowKey{uuid, hash}

	a := s.asking[key]
	if a == nil || a.start != req.Start {
		a = &asking{uuid: uuid, tokenSHA256: hash, start: req.Start, answer: protocol.Answer{Do: protocol.Wait}}
		s.asking[key] = a
	}

	a.remoteAddr, a.disks, a.lastSeen = addr, req.Disks, s.now()

	if req.Wiped {
		delete(s.asking, key)
	}

	return a.answer
}

// Asking are the installed machines that wait for an answer, in the order of their addresses.
func (s *Store) Asking() []asking {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []asking

	for _, a := range s.asking {
		if a.answer.Do == protocol.Wait && s.now().Sub(a.lastSeen) < askedWithin {
			out = append(out, *a)
		}
	}

	slices.SortFunc(out, func(a, b asking) int { return cmp.Compare(a.remoteAddr, b.remoteAddr) })

	return out
}

// AnswerBoot answers a machine that asks, for this start of it alone.
func (s *Store) AnswerBoot(a asking, answer protocol.Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if now := s.asking[rowKey{a.uuid, a.tokenSHA256}]; now != nil && now.start == a.start {
		now.answer = answer
	}
}

// AsksBoot reports whether the machine at addr asks what to start, and so doesn't just stop there.
func (s *Store) AsksBoot(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, a := range s.asking {
		if a.remoteAddr == addr && a.answer.Do == protocol.Stay {
			return false
		}
	}

	at, ok := s.startsBy[addr]

	return ok && s.now().Sub(at) < time.Minute
}

// describeInstalled says in words which disks have an installed Talos.
func describeInstalled(disks []protocol.Disk) string {
	s := make([]string, len(disks))

	for i, d := range disks {
		parts := slices.DeleteFunc([]string{d.Model, humanSize(int64(d.Bytes)), prefixed("serial ", d.Serial)}, func(s string) bool { return s == "" }) //nolint:gosec // disk sizes fit
		s[i] = fmt.Sprintf("%s (%s)", d.Name, strings.Join(parts, ", "))
	}

	return strings.Join(s, " and ")
}

// mayWipe asks whether the disks that Talos is on may be wiped, on a machine that has started from
// its boot medium to be installed. With a no it starts its disk again, and we stop. Where we can't ask,
// it stays where it is, and sayStopped says what you can do.
func (b *bootstrapper) mayWipe(ctx context.Context, name string, a asking) error {
	if !b.p.Interactive() {
		b.store.AnswerBoot(a, protocol.Answer{Do: protocol.Stay})

		return nil
	}

	what := name
	if name == "" { // it boots from the ISO that they share
		name, what = "The machine at "+a.remoteAddr, "this machine"
	}

	ui.Info("%s has started from its boot medium, and Talos is already installed on %s", name, describeInstalled(a.disks))
	b.p.ForgetTyped()

	ok, err := b.p.YesNo(fmt.Sprintf("Wipe %s, and install %s?", ui.Plural(len(a.disks), "it", "them"), what), false)
	if err != nil {
		return err
	}

	if !ok {
		b.store.AnswerBoot(a, protocol.Answer{Do: protocol.Start})

		return fmt.Errorf("stopped. %s is left as it is, and starts from its disk", name)
	}

	if err := b.leaves(ctx, what); err != nil {
		return err
	}

	wipe := protocol.Answer{Do: protocol.Wipe}
	for _, d := range a.disks {
		wipe.Disks = append(wipe.Disks, d.Name)
	}

	b.agreed = append(b.agreed, a.disks...)
	b.store.AnswerBoot(a, wipe)
	ui.OK("%s wipes %s, and restarts from its boot medium", name, ui.Plural(len(a.disks), "it", "them"))

	return nil
}

// allAgreed reports whether you've let us wipe every disk that the installs wipe, on this run. They were
// installed on then, and are empty now. A disk may have another name since the machine restarted.
func (b *bootstrapper) allAgreed(machines []*waitingMachine) bool {
	for _, w := range machines {
		_, matched, err := b.installDisks(w)
		if err != nil || len(w.hw.wipe) > 0 {
			return false
		}

		for _, d := range matched {
			if d.Serial == "" || !slices.ContainsFunc(b.agreed, func(a protocol.Disk) bool { return a.Serial == d.Serial }) {
				return false
			}
		}
	}

	return true
}

// leaves takes a machine that is installed again out of the cluster, if it was in it and couldn't do so
// itself.
func (b *bootstrapper) leaves(ctx context.Context, name string) error {
	leave := b.leaving[name]
	if leave == nil {
		return nil
	}

	delete(b.leaving, name)

	return leave(ctx)
}
