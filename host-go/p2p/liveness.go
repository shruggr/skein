package p2p

import (
	"encoding/hex"
	"sort"
	"sync"

	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/membership"
)

// BeatStore is where the liveness tool persists the beats it keeps (host.db `live_beats`): *hostdb.DB.
type BeatStore interface {
	PutBeat(handle, topic string, b hostdb.Beat) error
	BeatsOf(handle string, topic *string) ([]hostdb.Beat, error)
	DropBeats(handle string, topic, sender *string) error
}

// liveBeat is a beat kept (liveness.ts LiveBeat): the sender's key (hex), the beat's time, body, the peer.
type liveBeat struct {
	beat   membership.Beat
	sender string
}

// senders is one topic's beats by sender in JavaScript Map order: a sender's newer beat keeps its place; one
// dropped and kept again goes last (sync reads them in this order: liveness.ts live).
type senders struct {
	keys []string
	m    map[string]liveBeat
}

func (s *senders) set(k string, b liveBeat) {
	if _, ok := s.m[k]; !ok {
		s.keys = append(s.keys, k)
	}
	s.m[k] = b
}

func (s *senders) del(k string) {
	if _, ok := s.m[k]; !ok {
		return
	}
	delete(s.m, k)
	for i, x := range s.keys {
		if x == k {
			s.keys = append(s.keys[:i:i], s.keys[i+1:]...)
			break
		}
	}
}

// liveness is liveness.ts Liveness (#138): per instance, its apps' liveness and the beats kept per topic (the
// latest per sender, newer than the longest window on the topic), persisted in the BeatStore when given.
type liveness struct {
	mu    sync.Mutex
	lives map[string][]membership.Live
	beats map[string]map[string]*senders // handle → topic → sender → latest
	now   func() int64
	store BeatStore
	kept  func(handle, topic string, b membership.Beat)
}

func newLiveness(now func() int64, store BeatStore) *liveness {
	return &liveness{lives: map[string][]membership.Live{}, beats: map[string]map[string]*senders{}, now: now, store: store}
}

// persist: a store failure changes nothing in memory nor any verdict (liveness.ts persist).
func (l *liveness) persist(f func(s BeatStore) error) {
	if l.store != nil {
		_ = f(l.store)
	}
}

// set is Liveness.set: the apps keep this liveness now; the beats of topics none keeps are dropped; the stored
// beats of the topics kept are judged again by observe (one that no longer counts deleted).
func (l *liveness) set(handle string, lives []membership.Live) {
	if len(lives) == 0 {
		l.drop(handle)
		return
	}
	keeps := func(t string) bool {
		for _, x := range lives {
			if x.Topic == t {
				return true
			}
		}
		return false
	}
	l.mu.Lock()
	l.lives[handle] = append([]membership.Live(nil), lives...)
	if kept := l.beats[handle]; kept != nil { // a Map's delete: the topic's beats go
		for t := range kept {
			if !keeps(t) {
				delete(kept, t)
			}
		}
	}
	l.mu.Unlock()
	if l.store == nil {
		return
	}
	var rows []hostdb.Beat
	l.persist(func(s BeatStore) (err error) { rows, err = s.BeatsOf(handle, nil); return })
	seen := map[string]bool{}
	for _, r := range rows {
		if !keeps(r.Topic) && !seen[r.Topic] {
			seen[r.Topic] = true
			t := r.Topic
			l.persist(func(s BeatStore) error { return s.DropBeats(handle, &t, nil) })
		}
	}
	for _, r := range rows {
		if !keeps(r.Topic) {
			continue
		}
		if l.observe(handle, r.Topic, r.Frame, r.From) != "accept" {
			t, snd := r.Topic, r.Sender
			l.persist(func(s BeatStore) error { return s.DropBeats(handle, &t, &snd) })
		}
	}
}

// topics: the topics handle's apps keep liveness for, each once, in order.
func (l *liveness) topics(handle string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := []string{}
	seen := map[string]bool{}
	for _, x := range l.lives[handle] {
		if !seen[x.Topic] {
			seen[x.Topic] = true
			out = append(out, x.Topic)
		}
	}
	return out
}

func (l *liveness) takes(handle, topic string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, x := range l.lives[handle] {
		if x.Topic == topic {
			return true
		}
	}
	return false
}

func (l *liveness) appsOn(handle, topic string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, x := range l.lives[handle] {
		if x.Topic == topic {
			out = append(out, x.App)
		}
	}
	return out
}

// windowOf: the longest window on topic among handle's apps (caller holds mu).
func (l *liveness) windowOf(handle, topic string) (int64, bool) {
	var w int64
	ok := false
	for _, x := range l.lives[handle] {
		if x.Topic == topic && (!ok || x.Window > w) {
			w, ok = x.Window, true
		}
	}
	return w, ok
}

// observe is Liveness.observe: a message on topic at handle's node, published by peer `from` → its verdict;
// a verified beat inside the window kept (the sender's latest replaces an older one), the stale ones dropped.
func (l *liveness) observe(handle, topic string, frame []byte, from string) string {
	l.mu.Lock()
	window, ok := l.windowOf(handle, topic)
	l.mu.Unlock()
	if !ok {
		return "ignore"
	}
	b, problem := membership.ParseBeat(topic, frame)
	if problem != "" {
		return "reject"
	}
	now := l.now()
	if now-b.At >= window || b.At-now > window {
		return "ignore"
	}
	b.From = from
	sender := hex.EncodeToString(b.Sender)
	l.mu.Lock()
	byTopic := l.beats[handle]
	if byTopic == nil {
		byTopic = map[string]*senders{}
		l.beats[handle] = byTopic
	}
	bySender := byTopic[topic]
	if bySender == nil {
		bySender = &senders{m: map[string]liveBeat{}}
		byTopic[topic] = bySender
	}
	was, had := bySender.m[sender]
	newer := !had || b.At > was.beat.At
	if newer {
		bySender.set(sender, liveBeat{beat: b, sender: sender})
	}
	var stale []string
	for _, k := range append([]string(nil), bySender.keys...) {
		if now-bySender.m[k].beat.At >= window {
			bySender.del(k)
			stale = append(stale, k)
		}
	}
	kept := l.kept
	l.mu.Unlock()
	if newer {
		l.persist(func(s BeatStore) error {
			return s.PutBeat(handle, topic, hostdb.Beat{Topic: topic, Sender: sender, At: b.At, From: from, Frame: frame})
		})
		if kept != nil {
			kept(handle, topic, b)
		}
	}
	for _, k := range stale {
		t, snd := topic, k
		l.persist(func(s BeatStore) error { return s.DropBeats(handle, &t, &snd) })
	}
	return "accept"
}

// read is Liveness.read: the beats live for app's liveness on topic, newest first; false: the app keeps none.
func (l *liveness) read(handle, app, topic string) ([]membership.Beat, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var w int64 = -1
	for _, x := range l.lives[handle] {
		if x.App == app && x.Topic == topic {
			w = x.Window
			break
		}
	}
	if w < 0 {
		return nil, false
	}
	now := l.now()
	out := l.inOrder(handle, topic, now, w)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At > out[j].At })
	return out, true
}

// live is Liveness.live: every beat live on topic at handle (newer than the longest window on it).
func (l *liveness) live(handle, topic string) []membership.Beat {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.windowOf(handle, topic)
	if !ok {
		return []membership.Beat{}
	}
	return l.inOrder(handle, topic, l.now(), w)
}

// inOrder: the beats on topic newer than w, in the Map's order (caller holds mu).
func (l *liveness) inOrder(handle, topic string, now, w int64) []membership.Beat {
	out := []membership.Beat{}
	s := l.beats[handle][topic]
	if s == nil {
		return out
	}
	for _, k := range s.keys {
		if x := s.m[k]; now-x.beat.At < w {
			out = append(out, x.beat)
		}
	}
	return out
}

// drop is Liveness.drop: handle forgotten, its stored beats too.
func (l *liveness) drop(handle string) {
	l.forget(handle)
	l.persist(func(s BeatStore) error { return s.DropBeats(handle, nil, nil) })
}

// forget is Liveness.forget: in memory only (the host stopping: the stored beats stay).
func (l *liveness) forget(handle string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.lives, handle)
	delete(l.beats, handle)
}
