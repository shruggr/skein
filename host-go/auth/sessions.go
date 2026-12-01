package auth

import (
	"container/list"
	"sync"
)

// Session is a session the host keeps (memory only): the client's identity and its handshake nonce, under
// the host's server nonce.
type Session struct{ Client, ClientNonce string }

// Sessions are the sessions per instance (brc104.ts:127-143): in memory, at most MaxSessions each in
// insertion order (a Put of a nonce already held keeps its place, as a JavaScript Map's set does), the
// oldest evicted. Never logged, never written: kept across an instance's stop, gone with the process. The
// zero value is ready.
type Sessions struct {
	mu sync.Mutex
	by map[string]*instanceSessions
}

type instanceSessions struct {
	order *list.List // of serverNonce
	m     map[string]entry
}

type entry struct {
	s  Session
	el *list.Element
}

// Get: the session under serverNonce at handle.
func (s *Sessions) Get(handle, serverNonce string) (Session, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if is := s.by[handle]; is != nil {
		e, ok := is.m[serverNonce]
		return e.s, ok
	}
	return Session{}, false
}

// Put keeps x under serverNonce at handle; past MaxSessions the oldest goes.
func (s *Sessions) Put(handle, serverNonce string, x Session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.by == nil {
		s.by = map[string]*instanceSessions{}
	}
	is := s.by[handle]
	if is == nil {
		is = &instanceSessions{order: list.New(), m: map[string]entry{}}
		s.by[handle] = is
	}
	if e, ok := is.m[serverNonce]; ok {
		is.m[serverNonce] = entry{s: x, el: e.el}
		return
	}
	is.m[serverNonce] = entry{s: x, el: is.order.PushBack(serverNonce)}
	for len(is.m) > MaxSessions {
		first := is.order.Front()
		is.order.Remove(first)
		delete(is.m, first.Value.(string))
	}
}

// Forget drops every session of handle (tests: a host that lost them).
func (s *Sessions) Forget(handle string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.by, handle)
}

// Size: how many sessions handle has.
func (s *Sessions) Size(handle string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if is := s.by[handle]; is != nil {
		return len(is.m)
	}
	return 0
}
