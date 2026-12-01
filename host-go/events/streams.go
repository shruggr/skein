package events

import (
	"sync"

	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/index"
)

// sentMax: how many ids sent an instance remembers (a start hands an awaited event over again).
const sentMax = 10_000

type sub struct {
	q       index.EventsQuery
	send    func(Delivered)
	end     func()
	holding bool
	held    []Delivered
}

type sentSet struct {
	order []string
	has   map[string]bool
}

// Streams is the registry of open streams, per instance (events.ts:132-207). send and end are called with
// the registry's lock held, in order: they must not block (the handler queues what it writes).
type Streams struct {
	mu   sync.Mutex
	read func(handle string, q index.EventsQuery) ([]Delivered, error)
	subs map[string][]*sub
	sent map[string]*sentSet
}

// NewStreams: a registry whose reads go to read (the instance's event index, read-only; nil: nothing).
func NewStreams(read func(handle string, q index.EventsQuery) ([]Delivered, error)) *Streams {
	return &Streams{read: read, subs: map[string][]*sub{}, sent: map[string]*sentSet{}}
}

// Read is the read, once (GET /events/… as JSON).
func (s *Streams) Read(handle string, q index.EventsQuery) ([]Delivered, error) {
	if s.read == nil {
		return nil, nil
	}
	return s.read(handle, q)
}

// Count: how many streams handle has open.
func (s *Streams) Count(handle string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.subs[handle])
}

// Subscribe opens a stream for handle (events.ts:153-170): the read sent, then each new matching event as
// it is handed over (what came during the read, after it, once). send writes one event; end ends the stream
// (the instance stopping). The returned forget drops it (the client went).
func (s *Streams) Subscribe(handle string, q index.EventsQuery, send func(Delivered), end func()) (func(), error) {
	x := &sub{q: q, send: send, end: end, holding: true}
	s.mu.Lock()
	s.subs[handle] = append(s.subs[handle], x)
	s.mu.Unlock()
	forget := func() { s.remove(handle, x) }
	firstRead, err := s.Read(handle, q)
	if err != nil {
		forget()
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	held := x.held
	x.held, x.holding = nil, false
	if !s.has(handle, x) {
		return forget, nil // gone meanwhile
	}
	had := map[string]bool{}
	for _, d := range firstRead {
		had[d.ID] = true
	}
	for _, d := range firstRead {
		x.send(d)
	}
	for _, d := range held {
		if !had[d.ID] {
			x.send(d)
		}
	}
	return forget, nil
}

// Emitted: an event handed over for handle after its step's commit, with its place (events.ts:178-191):
// sent as it is to each open stream it matches — no store read. Only a fact the index holds; one handed over
// again is not sent again. (host.Followers.)
func (s *Streams) Emitted(handle string, rec map[string]any, place host.Place) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subs := s.subs[handle]
	if len(subs) == 0 {
		return
	}
	r := asDecoded(rec)
	name, ok := indexedName(r)
	if !ok {
		return
	}
	data, err := DataOf(r)
	if err != nil {
		return
	}
	d := Delivered{ID: IDOf(place), Event: name, Data: data}
	sent := s.sent[handle]
	if sent == nil {
		sent = &sentSet{has: map[string]bool{}}
		s.sent[handle] = sent
	}
	if sent.has[d.ID] {
		return
	}
	sent.has[d.ID] = true
	sent.order = append(sent.order, d.ID)
	if len(sent.order) > sentMax {
		delete(sent.has, sent.order[0])
		sent.order = sent.order[1:]
	}
	for _, x := range subs {
		if takes(x.q, name) {
			if x.holding {
				x.held = append(x.held, d)
			} else {
				x.send(d)
			}
		}
	}
}

func takes(q index.EventsQuery, name string) bool {
	if q.Prefix {
		return len(name) >= len(q.Name) && name[:len(q.Name)] == q.Name
	}
	return name == q.Name
}

// Drop closes every stream of handle (it stops).
func (s *Streams) Drop(handle string) {
	s.mu.Lock()
	subs := append([]*sub(nil), s.subs[handle]...)
	for _, x := range subs {
		s.removeLocked(handle, x)
	}
	s.mu.Unlock()
	for _, x := range subs {
		if x.end != nil {
			x.end()
		}
	}
}

// Stop closes them all (the host shuts down).
func (s *Streams) Stop() {
	s.mu.Lock()
	var hs []string
	for h := range s.subs {
		hs = append(hs, h)
	}
	s.mu.Unlock()
	for _, h := range hs {
		s.Drop(h)
	}
}

func (s *Streams) has(handle string, x *sub) bool {
	for _, y := range s.subs[handle] {
		if y == x {
			return true
		}
	}
	return false
}

func (s *Streams) remove(handle string, x *sub) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(handle, x)
}

func (s *Streams) removeLocked(handle string, x *sub) {
	subs := s.subs[handle]
	for i, y := range subs {
		if y == x {
			subs = append(subs[:i:i], subs[i+1:]...)
			break
		}
	}
	if len(subs) == 0 {
		delete(s.subs, handle)
		delete(s.sent, handle)
	} else {
		s.subs[handle] = subs
	}
}
