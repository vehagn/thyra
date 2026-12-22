package main

import (
	"cmp"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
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

// Machine is one row in the in-memory machine table. Nothing here is secret: the config
// and the expected token hash are unexported, so they never reach the JSON listing.
type Machine struct {
	UUID          string    `json:"uuid"`
	Serial        string    `json:"serial,omitempty"`
	MAC           string    `json:"mac,omitempty"`
	RemoteAddr    string    `json:"remoteAddr,omitempty"`
	TokenSHA256   string    `json:"tokenSha256,omitempty"` // hash of the token the machine presented
	State         State     `json:"state"`
	FirstSeen     time.Time `json:"firstSeen,omitzero"`
	LastSeen      time.Time `json:"lastSeen,omitzero"`
	Requests      int       `json:"requests"`
	ApprovedUntil time.Time `json:"approvedUntil,omitzero"`
	EnrolledAt    time.Time `json:"enrolledAt,omitzero"`
	// Reenrol is set when a machine that already fetched its config asks again. That is
	// normal after a reinstall, and an alarm otherwise.
	Reenrol bool `json:"reenrol,omitempty"`
	// NoSerial is set when the machine's URL asks for a serial number it doesn't have.
	// Talos waits 90 seconds for one before each ask.
	NoSerial bool `json:"noSerial,omitempty"`
	// TokenMismatches counts fetches of an approved config with the wrong token.
	TokenMismatches int `json:"tokenMismatches,omitempty"`

	config        []byte
	expectedToken string // hex sha256 the presented token must match
}

// Request is what a booting machine tells us about itself.
type Request struct {
	UUID       string
	Serial     string
	MAC        string
	Token      string
	RemoteAddr string
	// NoSerial: the machine was asked for its serial number and has none.
	NoSerial bool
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

var (
	ErrNotFound = errors.New("machine not found")
	ErrNoToken  = errors.New("an expected token hash is required")
)

// Store keeps the machine table in memory only. A restart forgets everything, which is fine:
// machines keep polling, so pending entries come back, and approvals are re-pushed.
type Store struct {
	mu       sync.Mutex
	machines map[string]*Machine
	// stopped are the addresses of the machines that stopped before they asked, and when
	// (reports.go).
	stopped    map[string]time.Time
	maxEntries int
	now        func() time.Time
}

func NewStore(maxEntries int) *Store {
	return &Store{
		machines:   map[string]*Machine{},
		stopped:    map[string]time.Time{},
		maxEntries: maxEntries,
		now:        time.Now,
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

func equalHash(a, b string) bool {
	if a == "" || b == "" {
		return false
	}

	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// Fetch records a config request and returns the config if the machine is approved and
// presented the right token. A returned config is removed from memory.
func (s *Store) Fetch(req Request) ([]byte, Outcome) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	tokenHash := HashToken(req.Token)

	m := s.getOrAddLocked(req.UUID)
	if m.FirstSeen.IsZero() {
		m.FirstSeen = now
	}

	m.Serial, m.MAC, m.RemoteAddr, m.TokenSHA256 = req.Serial, req.MAC, req.RemoteAddr, tokenHash
	m.NoSerial = req.NoSerial
	m.LastSeen = now
	m.Requests++

	switch m.State {
	case StateApproved:
		if m.expireIfDue(now) {
			return nil, OutcomeExpired
		}

		if !equalHash(tokenHash, m.expectedToken) {
			m.TokenMismatches++

			return nil, OutcomeTokenMismatch
		}

		cfg := m.config
		m.config = nil
		m.expectedToken = ""
		m.State = StateEnrolled
		m.EnrolledAt = now
		m.ApprovedUntil = time.Time{}

		return cfg, OutcomeServed
	case StateEnrolled:
		m.State = StatePending
		m.Reenrol = true

		return nil, OutcomeReenrol
	default:
		return nil, OutcomePending
	}
}

// Approve stores a rendered config for one machine until it is fetched or ttl passes.
// The machine does not have to have been seen yet.
func (s *Store) Approve(uuid string, config []byte, expectedTokenSHA256 string, ttl time.Duration) (Machine, error) {
	if expectedTokenSHA256 == "" {
		return Machine{}, ErrNoToken
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	m := s.getOrAddLocked(uuid)
	m.wipe()
	m.config = config
	m.expectedToken = expectedTokenSHA256
	m.State = StateApproved
	m.ApprovedUntil = s.now().Add(ttl)

	return m.public(), nil
}

// Revoke drops a waiting config and puts the machine back to pending.
func (s *Store) Revoke(uuid string) (Machine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.machines[uuid]
	if !ok {
		return Machine{}, ErrNotFound
	}

	m.wipe()
	m.State = StatePending

	return m.public(), nil
}

// Forget removes a machine from the table.
func (s *Store) Forget(uuid string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.machines[uuid]
	if !ok {
		return ErrNotFound
	}

	m.wipe()
	delete(s.machines, uuid)

	return nil
}

// Get returns a copy of one machine, without its config.
func (s *Store) Get(uuid string) (Machine, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, ok := s.machines[uuid]
	if !ok {
		return Machine{}, false
	}

	m.expireIfDue(s.now())

	return m.public(), true
}

// List returns a copy of every machine, without configs, oldest first.
func (s *Store) List() []Machine {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	out := make([]Machine, 0, len(s.machines))

	for _, m := range s.machines {
		m.expireIfDue(now)
		out = append(out, m.public())
	}

	slices.SortFunc(out, func(a, b Machine) int {
		return cmp.Or(a.FirstSeen.Compare(b.FirstSeen), cmp.Compare(a.UUID, b.UUID))
	})

	return out
}

// MarkStopped notes that the machine at addr stopped before it asked for a config.
func (s *Store) MarkStopped(addr string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if _, ok := s.stopped[addr]; ok || len(s.stopped) < s.maxEntries {
		s.stopped[addr] = s.now()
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
		if m.RemoteAddr == addr && m.State == StateEnrolled && m.EnrolledAt.After(t) {
			return true
		}
	}

	return false
}

// getOrAddLocked returns the machine with this uuid, adding a pending one (and making
// room for it) if it isn't known yet. Called with s.mu held.
func (s *Store) getOrAddLocked(uuid string) *Machine {
	if m, ok := s.machines[uuid]; ok {
		return m
	}

	s.evictLocked()

	m := &Machine{UUID: uuid, State: StatePending}
	s.machines[uuid] = m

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

		if oldest == nil || m.LastSeen.Before(oldest.LastSeen) {
			oldest = m
		}
	}

	if oldest != nil {
		delete(s.machines, oldest.UUID)
	}
}

// expireIfDue drops an approval whose ttl has passed and reports whether it did.
func (m *Machine) expireIfDue(now time.Time) bool {
	if m.State != StateApproved || !now.After(m.ApprovedUntil) {
		return false
	}

	m.wipe()
	m.State = StatePending

	return true
}

func (m *Machine) wipe() {
	clear(m.config)
	m.config = nil
	m.expectedToken = ""
	m.ApprovedUntil = time.Time{}
}

func (m *Machine) public() Machine {
	c := *m
	c.config = nil
	c.expectedToken = ""

	return c
}
