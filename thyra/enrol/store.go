package enrol

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"
	"sync"
	"time"
)

// State is where a machine is in the enrolment flow.
type State string

const (
	// StatePending means the machine has asked for a config and nobody has approved it.
	StatePending State = "pending"
	// StateApproved means a rendered config is waiting in memory for the machine to fetch it.
	StateApproved State = "approved"
	// StateEnrolled means the machine fetched its config. The config is gone from memory.
	StateEnrolled State = "enrolled"
)

// Machine is one row in the in-memory machine table.
type Machine struct {
	UUID        string
	Serial      string
	MAC         string
	RemoteAddr  string
	TokenSHA256 string // hash of the token the machine presented
	State       State

	firstSeen, lastSeen, approvedUntil, enrolledAt time.Time

	config []byte
}

// Request is what a booting machine tells us about itself.
type Request struct {
	UUID       string
	Serial     string
	MAC        string
	Token      string
	RemoteAddr string
}

// Outcome of a config fetch, used for logging.
type Outcome string

const (
	OutcomePending       Outcome = "pending"
	OutcomeServed        Outcome = "served"
	OutcomeExpired       Outcome = "expired"
	OutcomeTokenMismatch Outcome = "token-mismatch"
	OutcomeReenrol       Outcome = "reenrol"
)

// Store keeps the machine table in memory only. A restart forgets everything, which is fine:
// machines keep asking, so they come back.
type Store struct {
	mu sync.Mutex
	// machines go by UUID and token. The UUID alone isn't a secret, so anybody could take the
	// place of a machine that way.
	machines map[rowKey]*Machine
	// stopped are the addresses of the machines that stopped before they asked, and when
	// (reports.go).
	stopped map[string]time.Time
	// asking are the installed machines that ask what to start and that wanted picks, and startsBy
	// when the machine at an address last asked that (boot.go).
	asking     map[rowKey]*Asking
	wanted     func(uuid, tokenSHA256 string) bool
	startsBy   map[string]time.Time
	maxEntries int
	// Now is time.Now, unless a test has its own clock.
	Now func() time.Time
}

type rowKey struct{ uuid, tokenSHA256 string }

// NewStore has room for maxEntries machines, so that strangers can't fill up the memory.
func NewStore(maxEntries int) *Store {
	return &Store{
		machines:   map[rowKey]*Machine{},
		stopped:    map[string]time.Time{},
		asking:     map[rowKey]*Asking{},
		startsBy:   map[string]time.Time{},
		maxEntries: maxEntries,
		Now:        time.Now,
	}
}

// HashToken returns the hex sha256 of a token, or "" for an empty token.
func HashToken(token string) string {
	if token == "" {
		return ""
	}

	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}

// Fetch records a config request and returns the config if the machine is approved and
// presented the right token. A returned config is removed from memory.
func (s *Store) Fetch(req Request) ([]byte, Outcome) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.Now()
	tokenHash := HashToken(req.Token)

	m := s.getOrAddLocked(req.UUID, tokenHash)
	if m.firstSeen.IsZero() {
		m.firstSeen = now
	}

	m.Serial, m.MAC, m.RemoteAddr = req.Serial, req.MAC, req.RemoteAddr
	m.lastSeen = now

	switch m.State {
	case StateApproved:
		if m.expireIfDue(now) {
			return nil, OutcomeExpired
		}

		if tokenHash == "" {
			return nil, OutcomeTokenMismatch
		}

		cfg := m.config
		m.config = nil
		m.State = StateEnrolled
		m.enrolledAt = now
		m.approvedUntil = time.Time{}

		return cfg, OutcomeServed
	case StateEnrolled:
		m.State = StatePending

		return nil, OutcomeReenrol
	default:
		for k, other := range s.machines {
			if k.uuid == req.UUID && other.State == StateApproved {
				return nil, OutcomeTokenMismatch
			}
		}

		return nil, OutcomePending
	}
}

// Approve stores a rendered config for one machine until it is fetched or ttl passes.
// The machine does not have to have been seen yet.
func (s *Store) Approve(uuid string, config []byte, tokenSHA256 string, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.getOrAddLocked(uuid, tokenSHA256)
	m.wipe()
	m.config = config
	m.State = StateApproved
	m.approvedUntil = s.Now().Add(ttl)
}

// List returns a copy of every machine, without configs, oldest first.
func (s *Store) List() []Machine {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.Now()
	out := make([]Machine, 0, len(s.machines))

	for _, m := range s.machines {
		m.expireIfDue(now)
		out = append(out, m.public())
	}

	slices.SortFunc(out, func(a, b Machine) int {
		return cmp.Or(a.firstSeen.Compare(b.firstSeen), cmp.Compare(a.UUID, b.UUID))
	})

	return out
}

// MarkStopped notes that the machine at addr stopped before it asked for a config.
func (s *Store) MarkStopped(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.stopped[addr]; ok || len(s.stopped) < s.maxEntries {
		s.stopped[addr] = s.Now()
	}
}

// UnmarkStopped notes that the machine at addr goes on.
func (s *Store) UnmarkStopped(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	delete(s.stopped, addr)
}

// Stopped are the addresses of the machines that stopped before they asked, and when.
func (s *Store) Stopped() map[string]time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()

	return maps.Clone(s.stopped)
}

// ServedSince reports whether a machine at addr has fetched its config since t.
func (s *Store) ServedSince(addr string, t time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, m := range s.machines {
		if m.RemoteAddr == addr && m.State == StateEnrolled && m.enrolledAt.After(t) {
			return true
		}
	}

	return false
}

// getOrAddLocked returns the machine with this uuid and token, adding a pending one (and making
// room for it) if it isn't known yet. Called with s.mu held.
func (s *Store) getOrAddLocked(uuid, tokenSHA256 string) *Machine {
	key := rowKey{uuid, tokenSHA256}
	if m, ok := s.machines[key]; ok {
		return m
	}

	s.evictLocked()

	m := &Machine{UUID: uuid, TokenSHA256: tokenSHA256, State: StatePending}
	s.machines[key] = m

	return m
}

// evictLocked makes room for one more entry by dropping the pending machine seen least
// recently. Approved machines are never evicted. Called with s.mu held.
func (s *Store) evictLocked() {
	if len(s.machines) < s.maxEntries {
		return
	}

	var oldest *Machine

	for _, m := range s.machines {
		if m.State == StateApproved {
			continue
		}

		if oldest == nil || m.lastSeen.Before(oldest.lastSeen) {
			oldest = m
		}
	}

	if oldest != nil {
		delete(s.machines, rowKey{oldest.UUID, oldest.TokenSHA256})
	}
}

// expireIfDue drops an approval whose ttl has passed and reports whether it did.
func (m *Machine) expireIfDue(now time.Time) bool {
	if m.State != StateApproved || !now.After(m.approvedUntil) {
		return false
	}

	m.wipe()
	m.State = StatePending

	return true
}

func (m *Machine) wipe() {
	clear(m.config)
	m.config = nil
	m.approvedUntil = time.Time{}
}

func (m *Machine) public() Machine {
	c := *m
	c.config = nil

	return c
}
