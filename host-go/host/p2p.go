package host

// The host's libp2p and overlay-sync wiring (plan-go-host-g3-g5.md I.17 R-host, package GHW): the Node router's
// ties between P2PHost / OverlaySync and the instances (src/host/router.ts), behind Options.P2P and Options.Sync.
// With P2P nil every path here is a no-op and the host behaves as built for G1/G2 (Node's router with no peer
// keys). What is here, each the Node router's:
//   - at load, each instance's apps' subscriptions, beacons and liveness folded from its log (:1197-1202 over
//     membership.EmittedEvents and the index reader's threads, R-index), then its node declared by the host's
//     setting (declareP2P :1419-1427: host.db `libp2p` off / on / unset) — and again when its route table moves
//     (syncDispatch) or an app emits a membership event (topicEvent :1463-1500);
//   - inbound gossip: an overlay's `admit` on a topic one of its apps beacons `<topic>-live` on → the sync's
//     announce (p2pInbound :715-727); everything else ignored (gossip is the host's);
//   - a beat kept from a peer → the sync's reconcile, and the peer remembered in host.db (:379, rememberPeer
//     :1567-1572); at a load, the remembered peers asked at once (askKnownPeers :1581-1596);
//   - the announcement of each admitted fact on every topic of it (announceSteaks :1051-1071) and the load's
//     catch-up of what a restart left owed (catchUpAnnouncements :1104-1134; CatchUp: the same, now);
//   - the sync's reads of our own overlay (overlayRead :1605-1612), the beat's signature (signAs :690-695).

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"unicode/utf16"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/images"
	"github.com/shruggr/skein/host-go/index"
	"github.com/shruggr/skein/host-go/machine"
	"github.com/shruggr/skein/host-go/membership"
	"github.com/shruggr/skein/host-go/store"
	"github.com/shruggr/skein/host-go/wallet"
)

// Verdicts on an inbound topic message (p2p.Verdict's values: Accept, Reject, Ignore).
const (
	VerdictAccept = iota
	VerdictReject
	VerdictIgnore
)

// PeerKeepMs is Router.PEER_KEEP_MS: how long a peer that beat on a topic is remembered without beating again.
const PeerKeepMs = 30 * 86_400_000

const liveSuffix = "-live"

// messageProtocol is the beat's signature (#126, router.ts signAs): [2, "metanet handles envelope"] / "send" / anyone.
var messageProtocol = wallet.Protocol{Level: 2, Name: "metanet handles envelope"}

// ------------------------------------------------------------------ membership at load

// setLog is what membership.EmittedEvents reads of a set: its blocks and the index reader's threads.
type setLog struct {
	store.Set
	r *index.Reader
}

func (s setLog) Threads() ([][]byte, error)              { return s.r.Threads() }
func (s setLog) History(origin []byte) ([][]byte, error) { return s.r.History(origin) }

// foldMembership (router.ts:1196-1202): the apps' subscriptions, beacons and liveness folded from the
// instance's log, the set read only beside its machine; each read's failure a line and none.
func (h *Host) foldMembership(handle string) (subs []membership.Subscription, beacons []membership.Beacon, live []membership.Live) {
	if h.o.P2P == nil {
		return nil, nil, nil
	}
	read := func(what string, f func(rec map[string]any) (any, bool), fold func([]any)) {
		evs, err := h.emitted(handle, f)
		if err != nil {
			h.say(handle, "libp2p: the "+what+" not read: "+err.Error())
			return
		}
		fold(evs)
	}
	read("subscriptions", func(rec map[string]any) (any, bool) { e, refused := membership.SubscriptionEvent(rec); return e, refused == "" },
		func(evs []any) { subs = membership.FoldSubscriptions(evs, nil) })
	read("beacons", func(rec map[string]any) (any, bool) { e, refused := membership.BeaconEvent(rec); return e, refused == "" },
		func(evs []any) { beacons = membership.FoldBeacons(evs, nil) })
	read("liveness", func(rec map[string]any) (any, bool) { e, refused := membership.LivenessEvent(rec); return e, refused == "" },
		func(evs []any) { live = membership.FoldLiveness(evs, nil) })
	return subs, beacons, live
}

// emitted: membership.EmittedEvents over handle's set (no set, or no state yet: none).
func (h *Host) emitted(handle string, read func(rec map[string]any) (any, bool)) ([]any, error) {
	row, ok := h.Row(handle)
	if !ok || row.Store != h.o.Spec {
		return nil, nil
	}
	set, err := h.o.Store.Set(handle, true)
	if err != nil {
		return nil, err
	}
	if _, ok, err := set.Pointer(index.Pointer); err != nil || !ok {
		return nil, err
	}
	return membership.EmittedEvents(setLog{set, index.Open(set)}, read)
}

// appsOf (router.ts:249): the apps the route table names (rowApp), in the rows' order.
func appsOf(rows []map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, r := range rows {
		if a := images.RowApp(r); a != "" {
			out[a] = true
		}
	}
	return out
}

func appList(rows []map[string]any) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range rows {
		if a := images.RowApp(r); a != "" && !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

// followRows is syncDispatch's membership half (router.ts:1400-1405): an uninstalled app's beacons and liveness
// stop (an app with no row left in the table); then the node declared again.
func (h *Host) followRows(l *Loaded, first bool) {
	if h.o.P2P == nil {
		return
	}
	l.mu.Lock()
	if len(l.beacons) > 0 || len(l.live) > 0 {
		apps := appsOf(l.rows)
		bs := l.beacons[:0:0]
		for _, b := range l.beacons {
			if apps[b.App] {
				bs = append(bs, b)
			}
		}
		lv := l.live[:0:0]
		for _, x := range l.live {
			if apps[x.App] {
				lv = append(lv, x)
			}
		}
		l.beacons, l.live = bs, lv
	}
	l.mu.Unlock()
	h.declareP2P(l, first)
}

// declareP2P (router.ts:1419-1427): the instance's node as the host's setting says (host.db `libp2p` as
// loaded): off — no node, whatever its apps declare (one line at load when they declare any); on — a node even
// with no topic; unset — a node when its apps subscribe, beacon or take liveness. Then its beacons and liveness.
func (h *Host) declareP2P(l *Loaded, first bool) {
	p := h.o.P2P
	if p == nil {
		return
	}
	handle := l.Row.Handle
	setting := ""
	if l.Row.Libp2p != nil {
		setting = *l.Row.Libp2p
	}
	l.mu.Lock()
	topics := membership.SubscribedTopics(l.subs)
	beacons := append([]membership.Beacon(nil), l.beacons...)
	live := append([]membership.Live(nil), l.live...)
	l.mu.Unlock()
	asked := len(topics) > 0 || len(beacons) > 0 || len(live) > 0
	if setting == "off" && asked && first {
		h.say(handle, "libp2p: off by the host's setting: no node, though its apps declare topics, beacons or liveness")
	}
	var c *NodeConfig
	if setting != "off" {
		c = nodeConfig(topics, len(beacons) > 0 || len(live) > 0 || setting == "on")
	}
	if err := p.Declare(handle, c); err != nil {
		what := "not reconfigured"
		if first {
			what = "not started"
		}
		h.say(handle, "libp2p: "+what+": "+err.Error())
	}
	if beacons == nil {
		beacons = []membership.Beacon{}
	}
	if live == nil {
		live = []membership.Live{}
	}
	p.Beacons(handle, beacons)
	p.Liveness(handle, live)
}

// nodeConfig is p2p.ts libp2pConfig: no topic and no reason for a node → none; else its topics, each once.
func nodeConfig(subscribed []string, node bool) *NodeConfig {
	if len(subscribed) == 0 && !node {
		return nil
	}
	seen := map[string]bool{}
	topics := []string{}
	for _, t := range subscribed {
		if !seen[t] {
			seen[t] = true
			topics = append(topics, t)
		}
	}
	return &NodeConfig{Topics: topics}
}

// loadedOrLoading: the instance loaded, or the one its load in progress gives (router.ts `this.loaded.get(h) ??
// await this.loading.get(h)`); nil when neither (or the load failed, or its machine is gone).
func (h *Host) loadedOrLoading(handle string) *Loaded {
	h.mu.Lock()
	if l, ok := h.loaded.get(handle); ok {
		h.mu.Unlock()
		if gone(l.Machine) {
			return nil
		}
		return l
	}
	c := h.loading[handle]
	h.mu.Unlock()
	if c == nil {
		return nil
	}
	<-c.done
	if c.l == nil || gone(c.l.Machine) {
		return nil
	}
	return c.l
}

// topicEvent (router.ts:1463-1500): a subscribe / unsubscribe / beacon / unbeacon / liveness / unliveness
// record from handle, after its step's commit: folded into the instance's membership and its node declared
// again, one event after another in the order the instance emitted them (Node applies each as it arrives, on
// its one thread: the same order); Settled waits for it. A record the membership reader refuses is a line.
func (h *Host) topicEvent(handle string, rec map[string]any) {
	event, _ := rec["event"].(string)
	var e any
	var refused, applied string
	switch event {
	case "beacon", "unbeacon":
		e, refused = membership.BeaconEvent(rec)
	case "liveness", "unliveness":
		e, refused = membership.LivenessEvent(rec)
	default:
		e, refused = membership.SubscriptionEvent(rec)
		switch x := e.(type) {
		case membership.Subscribe:
			applied = fmt.Sprintf("libp2p: subscribe %s (app %s)", x.Sub.Topic, x.Sub.App)
		case membership.Unsubscribe:
			applied = fmt.Sprintf("libp2p: unsubscribe %s (app %s)", x.Topic, x.App)
		}
	}
	if refused != "" {
		h.say(handle, "libp2p: "+jsString(rec["event"])+": "+refused)
		return
	}
	h.onMemberChain(handle, func() {
		l := h.loadedOrLoading(handle)
		if l == nil {
			return
		}
		l.mu.Lock()
		switch e.(type) {
		case membership.BeaconOn, membership.Unbeacon:
			l.beacons = membership.FoldBeacons([]any{e}, l.beacons)
		case membership.LivenessOn, membership.Unliveness:
			l.live = membership.FoldLiveness([]any{e}, l.live)
		default:
			l.subs = membership.FoldSubscriptions([]any{e}, l.subs)
		}
		l.mu.Unlock()
		if applied != "" {
			h.say(handle, applied)
		}
		h.declareP2P(l, false)
	})
}

// onMemberChain: f after the membership events queued before it for handle (Settled waits for it).
func (h *Host) onMemberChain(handle string, f func()) {
	h.mu.Lock()
	prev := h.memberTail[handle]
	mine := make(chan struct{})
	h.memberTail[handle] = mine
	h.mu.Unlock()
	h.track(func() {
		if prev != nil {
			<-prev
		}
		f()
		close(mine)
		h.mu.Lock()
		if h.memberTail[handle] == mine {
			delete(h.memberTail, handle)
		}
		h.mu.Unlock()
	})
}

// ------------------------------------------------------------------ inbound gossip, beats, the sync's reads

// Inbound is p2pInbound (router.ts:715-727): an inbound topic message for handle. An overlay's `admit` on a
// topic one of its apps beacons `<topic>-live` on goes to the sync (the host fetches it); everything else is
// ignored — nothing of gossip goes to the instance. Always VerdictIgnore.
func (h *Host) Inbound(handle, topic string, from []byte, body []byte) int {
	fromID := ""
	if id, err := peer.IDFromBytes(from); err == nil {
		fromID = id.String()
	}
	app, ok := h.OverlayOf(handle, topic+liveSuffix)
	if ok && h.o.Sync != nil && fromID != "" {
		if txid, ok := membership.AdmitOf(topic, body); ok {
			h.o.Sync.Admit(handle, app, topic, txid, fromID)
		}
	}
	return VerdictIgnore
}

// OnBeat (router.ts:379): a beat newly kept from another peer on topic → the sync's reconcile, and the peer
// remembered when an overlay app of the instance beats on that topic.
func (h *Host) OnBeat(handle, topic string, b membership.Beat) {
	if h.o.Sync != nil {
		h.o.Sync.Beat(handle, topic, b)
	}
	h.track(func() { h.rememberPeer(handle, topic, b.From) })
}

// rememberPeer (router.ts:1567-1572): the peer and its addresses (the node's peer store) upserted into host.db
// `topic_peers` under the overlay topic; a failure is a line.
func (h *Host) rememberPeer(handle, liveTopic, p string) {
	if !strings.HasSuffix(liveTopic, liveSuffix) || h.o.P2P == nil {
		return
	}
	if _, ok := h.OverlayOf(handle, liveTopic); !ok {
		return
	}
	addrs := h.o.P2P.PeerAddrs(handle, p)
	if addrs == nil {
		addrs = []string{}
	}
	if err := h.o.DB.SeenPeer(handle, strings.TrimSuffix(liveTopic, liveSuffix), p, addrs, stampMs(h.now())); err != nil {
		h.say(handle, fmt.Sprintf("sync: peer %s not remembered: %s", p, err.Error()))
	}
}

// SignBeat is signAs (router.ts:690-695): data signed by handle's signer, BRC-169's way (a beacon's beat).
func (h *Host) SignBeat(handle string, data []byte) ([]byte, error) {
	if _, ok := h.Row(handle); !ok {
		return nil, fmt.Errorf("no instance %s", handle)
	}
	return h.o.Keys.Wallet(handle, h.rand).CreateSignature(messageProtocol, "send", "anyone", data)
}

// Identity: handle's identity key as host.db records it (router.ts p2p `identity`), 33 bytes.
func (h *Host) Identity(handle string) ([]byte, bool) {
	row, ok := h.Row(handle)
	if !ok || row.Identity == nil || *row.Identity == "" {
		return nil, false
	}
	b, err := hex.DecodeString(*row.Identity)
	if err != nil {
		return nil, false
	}
	return b, true
}

func (h *Host) beaconOn(handle, liveTopic string) (membership.Beacon, bool) {
	h.mu.Lock()
	l, ok := h.loaded.get(handle)
	h.mu.Unlock()
	if !ok {
		return membership.Beacon{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, b := range l.beacons {
		if b.Topic == liveTopic {
			return b, true
		}
	}
	return membership.Beacon{}, false
}

// OverlayOf (router.ts:385): the app of the loaded instance beaconing on liveTopic.
func (h *Host) OverlayOf(handle, liveTopic string) (string, bool) {
	b, ok := h.beaconOn(handle, liveTopic)
	return b.App, ok
}

// OwnBeat (router.ts:387): our own beacon's body on liveTopic.
func (h *Host) OwnBeat(handle, liveTopic string) ([]byte, bool) {
	b, ok := h.beaconOn(handle, liveTopic)
	return b.Body, ok
}

// OverlayRead is overlayRead (router.ts:1605-1612): our own overlay's read row /<app>/<fn> asked through CHECK —
// nothing written — with the query; its answer's body (JSON), or an error naming another status.
func (h *Host) OverlayRead(ctx context.Context, handle, app, fn string, q url.Values) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	qs := searchParams(q)
	if qs != "" {
		qs = "?" + qs
	}
	rec := map[string]any{"kind": "request", "payload": map[string]any{
		"method": "GET", "path": "/" + app + "/" + fn, "query": qs, "headers": map[string]any{}, "body": []byte{},
	}}
	o, err := h.carryIn(ctx, handle, machine.Arrival{Request: rec})
	if err != nil {
		return nil, err
	}
	a := door.HTTPOf(o)
	if a.Status != 200 {
		return nil, fmt.Errorf("%s.%s: %d %s", app, fn, a.Status, jsSlice(wallet.DecodeLossy(a.Body), 200))
	}
	return a.Body, nil
}

// queryOrder: the keys of sync.ts's overlay reads in the order it writes them (holds {txid}; anchors {topic,
// heights}; admitted {topic, fromHeight, toHeight}), so the query is the bytes Node's URLSearchParams makes.
var queryOrder = []string{"topic", "txid", "heights", "fromHeight", "toHeight"}

// searchParams is `new URLSearchParams(query).toString()` over the sync's reads: keys in the order above (any
// other after them, sorted), application/x-www-form-urlencoded as the URL standard serializes it.
func searchParams(q url.Values) string {
	var keys []string
	seen := map[string]bool{}
	for _, k := range queryOrder {
		if _, ok := q[k]; ok {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	var rest []string
	for k := range q {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	keys = append(keys, rest...)
	var b strings.Builder
	for _, k := range keys {
		for _, v := range q[k] {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(formEncode(k))
			b.WriteByte('=')
			b.WriteString(formEncode(v))
		}
	}
	return b.String()
}

// formEncode: the URL standard's application/x-www-form-urlencoded byte serializer.
func formEncode(s string) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ' ':
			b.WriteByte('+')
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
	return b.String()
}

// jsSlice: s.slice(0, n) in UTF-16 units.
func jsSlice(s string, n int) string {
	u := utf16.Encode([]rune(s))
	if len(u) > n {
		u = u[:n]
	}
	return string(utf16.Decode(u))
}

// askKnownPeers (router.ts:1581-1596): at a load, for each overlay topic the instance beats on, the peers host.db
// remembers (rows older than PeerKeepMs pruned first) dialled four at a time, failures dropped silently; each that
// answers asked at once (Sync.Reconnect: the locator and the tail).
func (h *Host) askKnownPeers(l *Loaded) error {
	handle := l.Row.Handle
	p, s := h.o.P2P, h.o.Sync
	if p == nil || s == nil {
		return nil
	}
	if _, err := h.o.DB.PrunePeers(stampMs(h.now()) - PeerKeepMs); err != nil {
		return err
	}
	type job struct {
		app, topic, peer string
		addrs            []string
	}
	var jobs []job
	l.mu.Lock()
	beacons := append([]membership.Beacon(nil), l.beacons...)
	l.mu.Unlock()
	self := p.PeerID(handle)
	for _, b := range beacons {
		if !strings.HasSuffix(b.Topic, liveSuffix) {
			continue
		}
		topic := strings.TrimSuffix(b.Topic, liveSuffix)
		peers, err := h.o.DB.TopicPeers(handle, topic)
		if err != nil {
			return err
		}
		for _, r := range peers {
			if r.Peer != self {
				jobs = append(jobs, job{b.App, topic, r.Peer, r.Addrs})
			}
		}
	}
	for i := 0; i < len(jobs); i += 4 {
		batch := jobs[i:min(i+4, len(jobs))]
		done := make(chan struct{}, len(batch))
		for _, j := range batch {
			go func(j job) {
				defer func() { done <- struct{}{} }()
				if err := p.Connect(context.Background(), handle, j.peer, j.addrs); err != nil {
					return // a peer gone: dropped silently
				}
				s.Reconnect(handle, j.app, j.topic, j.peer)
			}(j)
		}
		for range batch {
			<-done
		}
	}
	return nil
}

// ------------------------------------------------------------------ the announcements

// steak: one topic of an admitted fact to announce, with its admission (sync.ts admitBody).
type steak struct {
	topic          string
	outputs, coins []int64
}

// announceSteaks (router.ts:1051-1071): one admitted fact's announcements, published in order through p → true
// when the fact is done: every topic published (or published already in this run), or the instance has no node
// (the host runs no libp2p, or the instance has none) — which counts as done (the planner's ruling on Q1.2).
// False: a publish failed (its key forgotten, so a fact handed over again publishes).
func (h *Host) announceSteaks(handle, txid string, steaks []steak, p P2P) bool {
	if p == nil {
		h.say(handle, fmt.Sprintf("gossip: %s admitted: this host runs no libp2p: not announced", jsSlice8(txid)))
		return true
	}
	if !p.HasNode(handle) {
		h.say(handle, fmt.Sprintf("gossip: %s admitted: the instance has no libp2p node: not announced", jsSlice8(txid)))
		return true
	}
	done := true
	for _, s := range steaks {
		k := handle + " " + txid + " " + s.topic
		h.mu.Lock()
		_, had := h.announced.get(k)
		if !had {
			h.announced.set(k, struct{}{})
			if h.announced.size() > 100_000 {
				h.announced.del(h.announced.keys[0])
			}
		}
		h.mu.Unlock()
		if had {
			continue
		}
		n, err := p.Publish(handle, s.topic, membership.AdmitBody(txid, map[string][2][]int64{s.topic: {s.outputs, s.coins}}))
		if err != nil {
			h.mu.Lock()
			h.announced.del(k)
			h.mu.Unlock()
			done = false
			h.say(handle, fmt.Sprintf("gossip: %s admit on %s not published: %s", jsSlice8(txid), s.topic, err.Error()))
			continue
		}
		h.say(handle, fmt.Sprintf("gossip: %s admit published on %s (%d peer%s)", jsSlice8(txid), s.topic, n, plural(n)))
	}
	return done
}

// CatchUp is the load's catch-up run now (router.ts catchUpAnnouncements, NEW public: plan I.17, misfit 9):
// handle hydrated, then on its announcement chain the facts after its number published through via (nil: the
// host's own P2P) and the number advanced; it returns when that has run. The test op `catchup` passes compose's
// recording P2P, as first-cut:177-183 sets a stand-in `router.p2p` around the Node router's call.
func (h *Host) CatchUp(handle string, via P2P) error {
	l, err := h.Hydrate(handle)
	if err != nil {
		return err
	}
	if via == nil {
		via = h.o.P2P
	}
	<-h.catchUpWith(l, via)
	return nil
}

// catchUpAnnouncements: the load's catch-up through the host's own P2P.
func (h *Host) catchUpAnnouncements(l *Loaded) { h.catchUpWith(l, h.o.P2P) }

// catchUpWith (router.ts:1104-1134), on the instance's announcement chain: with a node, each app's
// `<app>/topic/tx/` facts after the number (the event index read from the store, no kernel call; none: from the
// start of the log), in place order; each admitted one announced as a live one is, the number advanced past each
// fact read, admitted or not; a failure stops it there, the instance left held. Without a node: nothing read or
// published, the hold released. The channel closes when it has run.
func (h *Host) catchUpWith(l *Loaded, p P2P) <-chan struct{} {
	handle := l.Row.Handle
	return h.onAnnounceChain(handle, func() error {
		if p == nil || !p.HasNode(handle) {
			h.release(handle)
			return nil
		}
		l.mu.Lock()
		rows, has := l.rows, l.hasRows
		l.mu.Unlock()
		if !has {
			h.say(handle, "gossip: the route table not read: no catch-up (held until the next load)")
			return nil
		}
		row, _ := h.Row(handle)
		var from string
		var after *index.Place
		if row.Announced != nil && *row.Announced != "" {
			from = *row.Announced
			if at, ok := placeOf(from); ok {
				after = &index.Place{S: at.S, I: at.I, Thread: at.Thread}
			}
		}
		var facts []fact
		for _, app := range appList(rows) {
			fs, err := h.readFacts(handle, index.EventsQuery{Name: app + "/topic/tx/", Prefix: true, After: after})
			if err != nil {
				return err
			}
			facts = append(facts, fs...)
		}
		sort.SliceStable(facts, func(i, j int) bool {
			a, b := facts[i].Place, facts[j].Place
			if a.S != b.S {
				return a.S < b.S
			}
			return a.I < b.I
		})
		published := 0
		for _, f := range facts {
			place := Place{S: f.Place.S, I: f.Place.I, Thread: f.Place.Thread}
			var txid string
			if m := reOvFact.FindStringSubmatch(f.Name); m != nil {
				txid = m[2]
			}
			rec, _ := f.rec.(map[string]any)
			if txid != "" && rec != nil && rec["verdict"] == "admitted" {
				// The catch-up reads the record as its DAG-JSON (EventStreams.read → JSON.parse): its topics in that text's order.
				if steaks, ok := h.steaksOf(handle, txid, rec["topics"], dagJSONKeys); ok {
					if !h.announceSteaks(handle, txid, steaks, p) {
						h.say(handle, fmt.Sprintf("gossip: the catch-up stopped at %s (held until the next load)", idOf(place)))
						return nil
					}
					published++
				}
			}
			if err := h.announceAdvance(handle, place); err != nil {
				return err
			}
		}
		h.release(handle)
		if published > 0 {
			if from == "" {
				from = "the start of the log"
			}
			h.say(handle, fmt.Sprintf("gossip: the catch-up announced %d admission%s after %s", published, plural(published), from))
		}
		return nil
	})
}

func (h *Host) release(handle string) {
	h.mu.Lock()
	delete(h.announceHeld, handle)
	h.mu.Unlock()
}

// int64s: an admission list as numbers (nums already checked them).
func int64s(v any) []int64 {
	a, _ := v.([]any)
	out := make([]int64, 0, len(a))
	for _, x := range a {
		switch n := x.(type) {
		case int64:
			out = append(out, n)
		case uint64:
			out = append(out, int64(n))
		case float64:
			out = append(out, int64(n))
		default:
			if b, ok := x.(interface{ Int64() int64 }); ok {
				out = append(out, b.Int64())
			}
		}
	}
	return out
}

// dagJSONKeys: a map's keys in the order JSON.parse of its DAG-JSON lists them: array indices ascending, then the
// rest as DAG-JSON writes them (sorted by their bytes).
func dagJSONKeys(m map[string]any) []string {
	var idx, rest []string
	for k := range m {
		if isIndex(k) {
			idx = append(idx, k)
		} else {
			rest = append(rest, k)
		}
	}
	sort.Slice(idx, func(i, j int) bool { return len(idx[i]) < len(idx[j]) || (len(idx[i]) == len(idx[j]) && idx[i] < idx[j]) })
	sort.Strings(rest)
	return append(idx, rest...)
}
