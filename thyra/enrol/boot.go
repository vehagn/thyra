package enrol

import (
	"cmp"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/vehagn/thyra/thyra/bootmedium/protocol"
)

// A machine that starts from its boot medium though Talos is installed on it asks what to do
// (bootmedium/chooser). It starts its disk unless we wait for that very machine, to install it. Then
// it stays until you've said whether its disk may be wiped.

// Asking is an installed machine that asks what to start.
type Asking struct {
	UUID, TokenSHA256, RemoteAddr string
	// start is another one each time that the machine starts.
	start    string
	Disks    []protocol.Disk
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
		s.Log.Warn("couldn't read what a boot medium asks", "remote", hostOf(r.RemoteAddr))
		http.Error(w, "bad request", http.StatusBadRequest)

		return
	}

	answer := s.Store.AskBoot(req, hostOf(r.RemoteAddr))
	s.Log.Info("an installed machine started from its boot medium", "uuid", req.UUID, "remote", hostOf(r.RemoteAddr), "wiped", req.Wiped, "answer", answer.Do)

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
		s.startsBy[addr] = s.Now()
	}

	if hash == "" || s.wanted == nil || !s.wanted(uuid, hash) || len(s.asking) >= s.maxEntries {
		return protocol.Answer{Do: protocol.Start}
	}

	key := rowKey{uuid, hash}

	a := s.asking[key]
	if a == nil || a.start != req.Start {
		a = &Asking{UUID: uuid, TokenSHA256: hash, start: req.Start, answer: protocol.Answer{Do: protocol.Wait}}
		s.asking[key] = a
	}

	a.RemoteAddr, a.Disks, a.lastSeen = addr, req.Disks, s.Now()

	if req.Wiped {
		delete(s.asking, key)
	}

	return a.answer
}

// Asking are the installed machines that wait for an answer, in the order of their addresses.
func (s *Store) Asking() []Asking {
	s.mu.Lock()
	defer s.mu.Unlock()

	var out []Asking

	for _, a := range s.asking {
		if a.answer.Do == protocol.Wait && s.Now().Sub(a.lastSeen) < askedWithin {
			out = append(out, *a)
		}
	}

	slices.SortFunc(out, func(a, b Asking) int { return cmp.Compare(a.RemoteAddr, b.RemoteAddr) })

	return out
}

// AnswerBoot answers a machine that asks, for this start of it alone.
func (s *Store) AnswerBoot(a Asking, answer protocol.Answer) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if now := s.asking[rowKey{a.UUID, a.TokenSHA256}]; now != nil && now.start == a.start {
		now.answer = answer
	}
}

// AsksBoot reports whether the machine at addr asks what to start, and so doesn't just stop there.
func (s *Store) AsksBoot(addr string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, a := range s.asking {
		if a.RemoteAddr == addr && a.answer.Do == protocol.Stay {
			return false
		}
	}

	at, ok := s.startsBy[addr]

	return ok && s.Now().Sub(at) < time.Minute
}
