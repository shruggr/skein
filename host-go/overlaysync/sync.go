// Package overlaysync is the host's half of overlay sync (plan-go-host-g3-g5.md I.16; the port of the
// Node host's src/host/sync.ts, shruggr/skein#150): keeping an overlay topic's admitted set equal across
// peers. The overlay engine keeps BRC-136's anchors and answers the sync frames; its beacon on
// `<topic>-live` carries {tipHeight, tipAnchor, tailDigest}. No timer, no retry on a clock, no backoff.
//
//	announce, then fetch  a peer's `admit {txid}` on <topic>: unless our overlay holds it (its `holds`
//	                      read) or a fetch of it is under way, that peer is asked `{kind: "tx"}` and the
//	                      BEEF handed to the overlay's sync row `/<app>/sync`. Per (handle, txid) the SET
//	                      of peers whose admit named it: one after another; the set exhausted, it waits
//	                      for a new admit. Taken: accepted, refused ERR_JUDGED (F1), or held now.
//	the beat              a beat newly kept from another peer on <topic>-live: one reconcile per
//	                      (handle, topic, peer) at a time, a new one only on a changed body.
//	mined history         when its tip anchor is not ours: the locator, then the peer's admitted lists
//	                      above the agreed height by ranges of RangeHeights spread across the peers whose
//	                      last beat has the same tip; each block checked against OUR chain state's
//	                      header before anything is fetched; a txid we lack: held by the chain app → ONE
//	                      proof (its path cut from the block's BUMP), else fetched as an announced one.
//	                      No range is planned above OUR header tip whatever tip the peer claims; the
//	                      locator's heights must be heights (an integer 0..2^32-1, agreed not above tip),
//	                      else a bad answer: a line, the reconcile ends, the peer kept. A block that
//	                      fails against our headers drops the peer for the rest of the run; a path we
//	                      fail to cut from a block that checked is not the peer lying: that transaction
//	                      skipped with a line, the rest go on (cut: the duplicate an odd level-0-only
//	                      BUMP leaves out written in first).
//	the tail              the mined side equal and the tail digest not ours: `{kind: "tail"}`, each txid
//	                      we do not hold fetched (parents first: the peer's order).
//	a start               Reconnect: the locator and the tail asked at once, no beat.
//
// Every transaction is fetched on its own and delivered as its own log entry ([D] "Why would we
// compress that?"). A failed request to a peer is an ordinary error: the next peer; never fatal.
package overlaysync

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/membership"
)

// JUDGED: F1 — the overlay's sync row refuses a delivery it judged already (409): taken.
const JUDGED = "ERR_JUDGED"

const live = "-live"

// Beat: a beat kept from a peer on a liveness topic — I.14's membership.Beat (build-GH8 request: the copy GH9
// carried until `membership` merged is now the alias, so *Sync meets host.Sync as written).
type Beat = membership.Beat

// Getter: an instance's set, read only (store.Set has it).
type Getter interface {
	Get(cid []byte) ([]byte, bool, error)
	Pointer(name string) ([]byte, bool, error)
}

// Options: what sync consumes (I.16), each the Node router's wiring (router.ts:384-416).
type Options struct {
	// OverlayOf: the app beaconing on liveTopic for handle (its overlay), if any.
	OverlayOf func(handle, liveTopic string) (app string, ok bool)
	// Local: our own overlay's read row /<app>/<fn> through CHECK (anchors, admitted, holds): its 200
	// answer's JSON body; another status an error (router.ts overlayRead :1605).
	Local func(ctx context.Context, handle, app, fn string, q url.Values) ([]byte, error)
	// OwnBeat: our own beacon's body on liveTopic, if any.
	OwnBeat func(handle, liveTopic string) ([]byte, bool)
	// Submit: a fetched BEEF to /<app>/sync (host.SubmitBeef(handle, SyncPath(app), beef)) → its
	// verdict, reason and code. ADDED reason (I.16 has (verdict, code)): the refusal's log line names it.
	Submit func(handle, app string, beef []byte) (verdict, reason, code string)
	// Read: the instance's set read only, for ChainHeader/ChainHolds; nil, nil when it has none.
	Read func(handle string) (Getter, error)
	// Proof: a proof the pull cut for a transaction the chain app holds (host.OfferProof(handle,
	// ProofRecord(txid, path))).
	Proof func(handle, txid string, path []byte) error
	// Request: one frame to peer's overlay app for topic → the answer frame (PeerRequest over p2p).
	Request func(ctx context.Context, handle, peer, app, topic string, frame []byte) ([]byte, error)
	// Beats: the live beats on liveTopic at handle (the latest per sender).
	Beats func(handle, liveTopic string) []Beat
	// Self: handle's own peer ID.
	Self func(handle string) string
	// RangeHeights: the heights per ranged pull; 0 = 1000.
	RangeHeights int
	Log          func(source, line string)
}

// announced: a transaction announced and not taken yet (per handle and txid): the peers that named it.
type announced struct {
	app, topic string
	peers      []string
	tried      map[string]bool
	fetching   bool
}

// Sync: one per host.
type Sync struct {
	o   Options
	ctx context.Context

	mu        sync.Mutex
	announced map[string]*announced      // "<handle> <txid>"
	running   map[string]bool            // "<handle> <topic> <peer>"
	seen      map[string]string          // the beat body (hex) that started, or ended, the last reconcile
	dropped   map[string]map[string]bool // per handle: peers caught serving a list that does not check
	stopped   bool
	n         int
	idle      chan struct{}

	// The chain state's reads (default: ChainHeader/ChainHolds over Options.Read); tests replace them.
	header  func(handle string, height any) (*Header, error)
	holdsTx func(handle string, txid any) (bool, error)
}

// New: a Sync over o.
func New(o Options) *Sync {
	s := &Sync{o: o, ctx: context.Background(), announced: map[string]*announced{}, running: map[string]bool{},
		seen: map[string]string{}, dropped: map[string]map[string]bool{}}
	s.header = s.chainHeader
	s.holdsTx = s.chainHolds
	return s
}

func (s *Sync) say(handle, line string) {
	if s.o.Log != nil {
		s.o.Log(handle, "sync: "+line)
	}
}

func (s *Sync) track(f func()) {
	s.mu.Lock()
	s.n++
	if s.n == 1 {
		s.idle = make(chan struct{})
	}
	s.mu.Unlock()
	go func() {
		defer func() {
			s.mu.Lock()
			s.n--
			if s.n == 0 {
				close(s.idle)
			}
			s.mu.Unlock()
		}()
		f()
	}()
}

// Busy: whether anything is under way (a reconcile, a fetch).
func (s *Sync) Busy() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n > 0
}

// Idle: returns when nothing is under way (or ctx ends).
func (s *Sync) Idle(ctx context.Context) error {
	for {
		s.mu.Lock()
		if s.n == 0 {
			s.mu.Unlock()
			return nil
		}
		ch := s.idle
		s.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Stop: nothing new starts; the announced transactions are forgotten (sync.ts stop). What is under
// way runs to its end (the node's stop aborts its requests).
func (s *Sync) Stop() {
	s.mu.Lock()
	s.stopped = true
	s.announced = map[string]*announced{}
	s.mu.Unlock()
}

func (s *Sync) isStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

func (s *Sync) isDropped(handle, peer string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped[handle][peer]
}

// ---------------------------------------------------------------- announce, then fetch

// Admit: a peer's `admit` for txid on topic, at handle whose overlay app runs the topic: fetched from
// that peer unless held or a fetch of it is under way; the peer joins the transaction's set either way.
func (s *Sync) Admit(handle, app, topic, txid, from string) {
	if w := s.announce(handle, app, topic, txid, from); w != nil {
		s.track(w)
	}
}

// announce: Admit's work, the state changed at once; the fetch it starts, if any (the pull and the
// tail run it in line).
func (s *Sync) announce(handle, app, topic, txid, peer string) func() {
	if s.isStopped() || peer == s.o.Self(handle) {
		return nil
	}
	k := handle + " " + txid
	s.mu.Lock()
	if e := s.announced[k]; e != nil {
		if !contains(e.peers, peer) {
			e.peers = append(e.peers, peer)
		}
		if e.fetching {
			s.mu.Unlock()
			return nil
		}
		e.fetching = true
		s.mu.Unlock()
		return func() { s.pursue(handle, k, txid, e) }
	}
	fresh := &announced{app: app, topic: topic, peers: []string{peer}, tried: map[string]bool{}, fetching: true}
	s.announced[k] = fresh
	s.mu.Unlock()
	return func() {
		if s.holds(handle, app, txid) {
			s.mu.Lock()
			delete(s.announced, k)
			fresh.fetching = false
			s.mu.Unlock()
			return
		}
		s.pursue(handle, k, txid, fresh)
	}
}

func contains(l []string, x string) bool {
	for _, y := range l {
		if y == x {
			return true
		}
	}
	return false
}

// holds: whether handle's overlay state reaches txid (its engine's `holds`: an answer naming a txid).
func (s *Sync) holds(handle, app, txid string) bool {
	v, err := s.local(handle, app, "holds", url.Values{"txid": {txid}})
	if err != nil {
		s.say(handle, fmt.Sprintf("holds %s: %s", txid, err))
		return false
	}
	_, ok := prop(v, "txid").(string)
	return ok
}

// local: Options.Local, its JSON answer parsed as JSON.parse does.
func (s *Sync) local(handle, app, fn string, q url.Values) (any, error) {
	b, err := s.o.Local(s.ctx, handle, app, fn, q)
	if err != nil {
		return nil, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return v, nil
}

// pursue: fetch an announced transaction from its peers, one after another, until one delivery is
// taken or none is left. Each exit clears `fetching` under the lock that decided it (sync.ts: the
// `finally` runs in the same tick as the decision), so an admit adding a peer is either seen by
// the loop or starts its own pursue — never added to a set no fetch will look at again.
func (s *Sync) pursue(handle, k, txid string, e *announced) {
	s.mu.Lock()
	e.fetching = true
	s.mu.Unlock()
	for {
		s.mu.Lock()
		if s.stopped || s.announced[k] != e {
			e.fetching = false
			s.mu.Unlock()
			return
		}
		peer := ""
		for _, p := range e.peers {
			if !e.tried[p] {
				peer = p
				break
			}
		}
		if peer == "" {
			e.fetching = false
			s.mu.Unlock()
			return // exhausted: a new admit adds a peer
		}
		e.tried[peer] = true
		s.mu.Unlock()
		taken, err := s.fetchInto(handle, peer, e.topic, txid)
		if err != nil {
			s.say(handle, fmt.Sprintf("%s: %s from %s: %s", e.topic, txid, peer, err))
			taken = false
		}
		if taken || s.holds(handle, e.app, txid) {
			s.mu.Lock()
			delete(s.announced, k)
			e.fetching = false
			s.mu.Unlock()
			return
		}
	}
}

// fetchInto: one transaction asked of peer and submitted to topic's overlay → whether it was taken
// (accepted, or refused as judged already: F1).
func (s *Sync) fetchInto(handle, peer, topic, txid string) (bool, error) {
	app, ok := s.o.OverlayOf(handle, topic+live)
	if !ok || app == "" {
		s.say(handle, fmt.Sprintf("%s: %s: no overlay beats on %s%s here", topic, txid, topic, live))
		return false, nil
	}
	frame, err := txFrame(topic, txid)
	if err != nil {
		return false, err
	}
	a, err := s.ask(handle, peer, "tx", topic, frame)
	if err != nil {
		return false, err
	}
	beef, ok := jsBytes(prop(a, "beef"))
	if !ok {
		return false, nil
	}
	verdict, reason, code := s.o.Submit(handle, app, beef)
	if verdict == "accept" || code == JUDGED {
		return true, nil
	}
	line := fmt.Sprintf("%s: %s from %s: %s", topic, txid, peer, verdict)
	if reason != "" {
		line += " (" + reason + ")"
	}
	s.say(handle, line)
	return false, nil
}

// ask: one frame of kind to peer for topic → its answer, refused when it is an error or another kind.
func (s *Sync) ask(handle, peer, kind, topic string, frame []byte) (any, error) {
	app, ok := s.o.OverlayOf(handle, topic+live)
	if !ok || app == "" {
		return nil, fmt.Errorf("%s: no overlay beats on it here", topic)
	}
	b, err := s.o.Request(s.ctx, handle, peer, app, topic, frame)
	if err != nil {
		return nil, err
	}
	a, err := decodeFrame(b)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, typeErrorRead(nil, "kind")
	}
	k := prop(a, "kind")
	if k == "error" {
		return nil, fmt.Errorf("%s: %s", peer, jsString(prop(a, "message")))
	}
	if k != kind {
		return nil, fmt.Errorf("%s: answered %s to %s", peer, jsString(k), kind)
	}
	return a, nil
}

// ---------------------------------------------------------------- the beat and the reconcile

// Beat: a beat newly kept on liveTopic from another peer: a reconcile from it when its body changed.
func (s *Sync) Beat(handle, liveTopic string, b Beat) {
	if s.isStopped() || !strings.HasSuffix(liveTopic, live) {
		return
	}
	app, ok := s.o.OverlayOf(handle, liveTopic)
	if !ok || app == "" || s.isDropped(handle, b.From) || b.From == s.o.Self(handle) {
		return
	}
	s.start(handle, app, strings.TrimSuffix(liveTopic, live), b.From, b.Body, true)
}

// Reconnect: a start — peer (one whose beats came before) asked at once, the locator and the tail,
// without a beat. One reconcile per peer, as for a beat.
func (s *Sync) Reconnect(handle, app, topic, peer string) {
	if s.isStopped() || s.isDropped(handle, peer) || peer == s.o.Self(handle) {
		return
	}
	s.start(handle, app, topic, peer, nil, false)
}

func (s *Sync) start(handle, app, topic, peer string, body []byte, hasBody bool) {
	k := handle + " " + topic + " " + peer
	s.mu.Lock()
	if s.running[k] {
		s.mu.Unlock()
		return // its end looks at the peer's latest beat
	}
	if hasBody {
		if v, ok := s.seen[k]; ok && v == hex.EncodeToString(body) {
			s.mu.Unlock()
			return
		}
		s.seen[k] = hex.EncodeToString(body)
	}
	s.running[k] = true
	s.mu.Unlock()
	s.track(func() {
		if err := s.reconcile(handle, app, topic, peer, body, hasBody); err != nil {
			s.say(handle, fmt.Sprintf("%s from %s: %s", topic, peer, err))
		}
		s.mu.Lock()
		delete(s.running, k)
		s.mu.Unlock()
		// A beat that came while it ran: the latest, if it is not the one already reconciled from.
		for _, x := range s.o.Beats(handle, topic+live) {
			if x.From != peer {
				continue
			}
			s.mu.Lock()
			v, ok := s.seen[k]
			again := !s.stopped && !(ok && v == hex.EncodeToString(x.Body))
			s.mu.Unlock()
			if again {
				s.start(handle, app, topic, peer, x.Body, true)
			}
			break
		}
	})
}

// syncBeat: a beat body's sync fields (skein-overlay topics.zig beatBody), as JavaScript reads them.
type syncBeat struct{ v any }

// beatFields: the body decoded, or ok false when it does not decode or decodes to a falsy value.
func beatFields(body []byte, has bool) (syncBeat, bool) {
	if !has {
		return syncBeat{}, false
	}
	v, err := decodeFrame(body)
	if err != nil || !truthy(v) {
		return syncBeat{}, false
	}
	return syncBeat{v}, true
}

func (b syncBeat) tip() (height float64, anchor []byte, ok bool) {
	h, okh := jsNumber(prop(b.v, "tipHeight"))
	a, oka := jsBytes(prop(b.v, "tipAnchor"))
	return h, a, okh && oka
}

func (b syncBeat) tailDigest() string {
	if d, ok := jsBytes(prop(b.v, "tailDigest")); ok {
		return hex.EncodeToString(d)
	}
	return ""
}

// anchorsAt: whether our anchors (fn `anchors`) at height name anchor.
func (s *Sync) anchorsAt(handle, app, topic string, height float64, anchor []byte) (bool, error) {
	at, err := s.anchors(handle, app, topic, []float64{height})
	if err != nil {
		return false, err
	}
	l, err := listOf(at, "at", "anchors", "some")
	if err != nil {
		return false, err
	}
	want := hex.EncodeToString(anchor)
	for _, x := range l {
		if x == nil {
			return false, typeErrorRead(nil, "height")
		}
		h, ok := jsNumber(prop(x, "height"))
		if ok && h == height && prop(x, "anchor") == want {
			return true, nil
		}
	}
	return false, nil
}

func (s *Sync) anchors(handle, app, topic string, heights []float64) (any, error) {
	q := url.Values{"topic": {topic}}
	if heights != nil {
		hs := make([]string, len(heights))
		for i, h := range heights {
			hs[i] = jsNumString(h)
		}
		q.Set("heights", strings.Join(hs, ","))
	}
	return s.local(handle, app, "anchors", q)
}

// listOf: v[key] as an array, with V8's TypeError texts when it is not one (the method the Node code
// calls on it named).
func listOf(v any, name, key, method string) ([]any, error) {
	if v == nil {
		return nil, typeErrorRead(nil, key)
	}
	x := prop(v, key)
	switch l := x.(type) {
	case []any:
		return l, nil
	case undef, nil:
		return nil, typeErrorRead(x, method)
	}
	return nil, fmt.Errorf("%s.%s.%s is not a function", name, key, method)
}

// reconcile: one reconcile with peer on topic — its mined history when its tip anchor is not ours,
// then its unmined tail when the mined side is equal and its tail digest is not ours. No beat (a
// start): both asked.
func (s *Sync) reconcile(handle, app, topic, peer string, body []byte, hasBody bool) error {
	theirs, ok := beatFields(body, hasBody)
	if hasBody && !ok {
		return nil
	}
	if !ok {
		if _, err := s.catchUp(handle, app, topic, peer, nil); err != nil {
			return err
		}
	} else if h, a, has := theirs.tip(); has {
		same, err := s.anchorsAt(handle, app, topic, h, a)
		if err != nil {
			return err
		}
		if !same {
			done, err := s.catchUp(handle, app, topic, peer, &tipRef{h, hex.EncodeToString(a)})
			if err != nil {
				return err
			}
			if !done {
				return nil // a range left for a later beat: the mined side is not equal yet
			}
		}
	}
	if s.isStopped() || s.isDropped(handle, peer) {
		return nil
	}
	if ok {
		// The mined side equal: its tip anchor ours at its height (after any pull), or neither has one.
		if h, a, has := theirs.tip(); has {
			same, err := s.anchorsAt(handle, app, topic, h, a)
			if err != nil || !same {
				return err
			}
		} else {
			at, err := s.anchors(handle, app, topic, nil)
			if err != nil {
				return err
			}
			if at == nil {
				return typeErrorRead(nil, "tipHeight")
			}
			if _, num := jsNumber(prop(at, "tipHeight")); num {
				return nil
			}
		}
		ownBody, hasOwn := s.o.OwnBeat(handle, topic+live)
		ours, okOurs := beatFields(ownBody, hasOwn)
		b := ""
		if okOurs {
			b = ours.tailDigest()
		}
		if theirs.tailDigest() == b {
			return nil
		}
	}
	return s.tail(handle, app, topic, peer)
}

// decodeFrame: dag-cbor's decode.
func decodeFrame(b []byte) (any, error) { return cbor.Decode(b) }
