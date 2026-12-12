package auth

import (
	"bytes"
	"container/list"
	"sync"
	"time"

	sdkauth "github.com/bsv-blockchain/go-sdk/auth"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
)

// The defaults of the session bounds (WP-H9).
const (
	DefaultMaxSessions    = 65536     // over the host
	DefaultMaxPerInstance = 1024      // per instance
	DefaultSessionIdle    = time.Hour // a session not used for this long is removed
)

// Outcome of Sessions.Take.
type Outcome int

const (
	// Live: the session is this instance's and the client's; the message nonce is claimed now.
	Live Outcome = iota
	// Unknown: no live session of this instance names that nonce, or it is another client's.
	Unknown
	// Replayed: the session is live and the message nonce was used on it already.
	Replayed
)

// Sessions: the host's BRC-103 sessions. The table is go-sdk's own auth.DefaultSessionManager, one
// per instance (made on first use); its ClaimMessageNonce is the used-nonce rule (at most 100,000 per
// session, the oldest forgotten: both SDKs' reference behaviour). Around it the host keeps only what
// go-sdk lacks: a bound on the number of sessions (over the host and per instance; the least recently
// used one is removed with RemoveSession) and idle expiry. In memory only: a restart forgets every
// session and every client shakes hands again. Safe for concurrent use.
type Sessions struct {
	max, perInstance int
	idle             time.Duration
	now              func() time.Time

	mu    sync.Mutex
	lru   *list.List // of *entry, the most recently used first (over the host)
	insts map[string]*held
	index map[string]*list.Element // handle\x00sessionNonce → its element in lru
}

type held struct {
	m   *sdkauth.DefaultSessionManager
	lru *list.List // of *entry, this instance's, the most recently used first
}

type entry struct {
	handle string
	s      *sdkauth.PeerSession
	peer   []byte
	used   time.Time
	at     *list.Element // in the instance's list
}

// NewSessions: bounds ≤ 0 take the defaults.
func NewSessions(max, perInstance int, idle time.Duration) *Sessions {
	if max <= 0 {
		max = DefaultMaxSessions
	}
	if perInstance <= 0 {
		perInstance = DefaultMaxPerInstance
	}
	if idle <= 0 {
		idle = DefaultSessionIdle
	}
	return &Sessions{max: max, perInstance: perInstance, idle: idle, now: time.Now,
		lru: list.New(), insts: map[string]*held{}, index: map[string]*list.Element{}}
}

// Len: the sessions held now (over the host).
func (s *Sessions) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lru.Len()
}

// Add keeps a handshake's session for the instance `handle`, removing the least recently used
// session past a bound.
func (s *Sessions) Add(handle string, se Session) error {
	pk, err := ec.PublicKeyFromBytes(se.Peer)
	if err != nil {
		return err
	}
	ps := &sdkauth.PeerSession{IsAuthenticated: true, SessionNonce: se.Nonce, PeerNonce: se.PeerNonce, PeerIdentityKey: pk}
	ps.TouchLastUpdate()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.expire(now)
	in := s.insts[handle]
	if in == nil {
		in = &held{m: sdkauth.NewSessionManager(), lru: list.New()}
		s.insts[handle] = in
	}
	if el, ok := s.index[handle+"\x00"+se.Nonce]; ok { // the same nonce again (the host's random): replace it
		s.remove(el)
		in = s.inst(handle)
	}
	for in.lru.Len() >= s.perInstance {
		s.remove(s.index[handle+"\x00"+in.lru.Back().Value.(*entry).s.SessionNonce])
		in = s.inst(handle)
	}
	for s.lru.Len() >= s.max {
		s.remove(s.lru.Back())
		in = s.inst(handle)
	}
	if err := in.m.AddSession(ps); err != nil {
		return err
	}
	e := &entry{handle: handle, s: ps, peer: append([]byte(nil), se.Peer...), used: now}
	e.at = in.lru.PushFront(e)
	s.index[handle+"\x00"+se.Nonce] = s.lru.PushFront(e)
	return nil
}

// inst: the instance's record, made again if a removal dropped it.
func (s *Sessions) inst(handle string) *held {
	in := s.insts[handle]
	if in == nil {
		in = &held{m: sdkauth.NewSessionManager(), lru: list.New()}
		s.insts[handle] = in
	}
	return in
}

// Take: the live session of the instance `handle` that a signed request names (its
// x-bsv-auth-your-nonce), for the client `peer` (its x-bsv-auth-identity-key), and the request's
// message nonce claimed on it (go-sdk ClaimMessageNonce). A session is found by go-sdk's GetSession
// AND the exact test SessionNonce == yourNonce (GetSession falls back to an identity-key lookup).
func (s *Sessions) Take(handle, yourNonce string, peer []byte, nonce string) (Session, Outcome) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.expire(now)
	in := s.insts[handle]
	el := s.index[handle+"\x00"+yourNonce]
	if in == nil || el == nil {
		return Session{}, Unknown
	}
	ps, err := in.m.GetSession(yourNonce)
	if err != nil || ps == nil || ps.SessionNonce != yourNonce || !ps.IsAuthenticated {
		return Session{}, Unknown
	}
	e := el.Value.(*entry)
	if !bytes.Equal(e.peer, peer) || !bytes.Equal(ps.PeerIdentityKey.Compressed(), peer) {
		return Session{}, Unknown
	}
	if !in.m.ClaimMessageNonce(yourNonce, nonce) {
		return Session{}, Replayed
	}
	e.used = now
	ps.TouchLastUpdate()
	s.lru.MoveToFront(el)
	in.lru.MoveToFront(e.at)
	return Session{Nonce: ps.SessionNonce, Peer: append([]byte(nil), e.peer...), PeerNonce: ps.PeerNonce}, Live
}

// Find: the live session of the instance `handle` named by yourNonce for the client `peer` — the
// lookup and the tests Take makes — WITHOUT claiming a message nonce, and refreshing neither its idle
// clock nor its place in the bounds' order (plan-ka-brc104 A-2, D-8): signing an answer on a session is
// not a new use of it. false: no such live session.
func (s *Sessions) Find(handle, yourNonce string, peer []byte) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire(s.now())
	in := s.insts[handle]
	el := s.index[handle+"\x00"+yourNonce]
	if in == nil || el == nil {
		return Session{}, false
	}
	ps, err := in.m.GetSession(yourNonce)
	if err != nil || ps == nil || ps.SessionNonce != yourNonce || !ps.IsAuthenticated {
		return Session{}, false
	}
	e := el.Value.(*entry)
	if !bytes.Equal(e.peer, peer) || !bytes.Equal(ps.PeerIdentityKey.Compressed(), peer) {
		return Session{}, false
	}
	return Session{Nonce: ps.SessionNonce, Peer: append([]byte(nil), e.peer...), PeerNonce: ps.PeerNonce}, true
}

// expire removes the sessions idle past the bound (the least recently used are at the back).
func (s *Sessions) expire(now time.Time) {
	for b := s.lru.Back(); b != nil && now.Sub(b.Value.(*entry).used) >= s.idle; b = s.lru.Back() {
		s.remove(b)
	}
}

// remove: one session out of go-sdk's manager (RemoveSession: its claims go with it) and out of the
// bounds' lists; an instance left with none is dropped.
func (s *Sessions) remove(el *list.Element) {
	if el == nil {
		return
	}
	e := el.Value.(*entry)
	s.lru.Remove(el)
	delete(s.index, e.handle+"\x00"+e.s.SessionNonce)
	if in := s.insts[e.handle]; in != nil {
		in.m.RemoveSession(e.s)
		in.lru.Remove(e.at)
		if in.lru.Len() == 0 {
			delete(s.insts, e.handle)
		}
	}
}

// Clear forgets every session (as a restart does).
func (s *Sessions) Clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.lru.Len() > 0 {
		s.remove(s.lru.Back())
	}
}
