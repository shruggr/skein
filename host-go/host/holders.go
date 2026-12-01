package host

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/index"
)

// The holder map (router.ts:933-978, SPEC 8): the instances holding each UNSETTLED transaction, by
// txid, followed from each instance's `chain/tx/<txid>` facts — `pending` or `seen` → remembered,
// `mined` → forgotten; `rejected` changes nothing (misfit 6, copied from Node until David answers Q2).

const txBox = "chain/tx/"

var (
	reTxFact = regexp.MustCompile(`^chain/tx/([0-9a-f]{64})$`)
	reOvFact = regexp.MustCompile(`^([a-z0-9][a-z0-9-]*)/topic/tx/([0-9a-f]{64})$`)
	rePlace  = regexp.MustCompile(`^(\d+)\.(\d+)\.([a-z0-9]+)$`)
)

func (h *Host) holdingFact(handle, txid string, status any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch status {
	case "pending", "seen":
		s, ok := h.holding.get(txid)
		if !ok {
			s = newOrdered[struct{}]()
			h.holding.set(txid, s)
		}
		s.set(handle, struct{}{})
	case "mined":
		s, ok := h.holding.get(txid)
		if !ok {
			return
		}
		s.del(handle)
		if s.size() == 0 {
			h.holding.del(txid)
		}
	}
}

// HoldersOf: the enabled instances the holder map names for txid (display hex).
func (h *Host) HoldersOf(txid string) []string {
	h.mu.Lock()
	var hs []string
	if s, ok := h.holding.get(strings.ToLower(txid)); ok {
		hs = s.keyList()
	}
	h.mu.Unlock()
	out := []string{}
	for _, x := range hs {
		if r, ok := h.Row(x); ok && r.Status == "enabled" {
			out = append(out, x)
		}
	}
	return out
}

// rebuildHolders (router.ts:965-978): each enabled instance's latest `chain/tx/` fact per txid, read
// from its store's event index (the set read only), no kernel started.
func (h *Host) rebuildHolders() error {
	h.mu.Lock()
	h.holding = newOrdered[*ordered[struct{}]]()
	h.mu.Unlock()
	rows, err := h.o.DB.List("enabled")
	if err != nil {
		return err
	}
	for _, row := range rows {
		evs, err := h.readFacts(row.Handle, index.EventsQuery{Name: txBox, Prefix: true, Latest: true})
		if err != nil {
			return err
		}
		for _, e := range evs {
			rec, _ := e.rec.(map[string]any)
			if rec == nil {
				continue
			}
			h.holdingFact(row.Handle, e.Name[len(txBox):], rec["status"])
		}
	}
	h.mu.Lock()
	n, txs := 0, h.holding.size()
	for _, s := range h.holding.values() {
		n += s.size()
	}
	h.mu.Unlock()
	if n > 0 {
		h.say("router", fmt.Sprintf("holders: %d unsettled transaction%s, %d holder%s, from the stores", txs, plural(txs), n, plural(n)))
	}
	return nil
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// Events is the read side of an instance's event index (the store read only, no kernel): no store
// (or no state yet) reads nothing.
func (h *Host) Events(handle string, q index.EventsQuery) ([]index.EventRow, error) {
	rows, _, err := h.readEvents(handle, q)
	return rows, err
}

func (h *Host) readEvents(handle string, q index.EventsQuery) ([]index.EventRow, interface {
	Get([]byte) ([]byte, bool, error)
}, error) {
	row, ok := h.Row(handle)
	if !ok || row.Store != h.o.Spec {
		return nil, nil, nil
	}
	set, err := h.o.Store.Set(handle, true)
	if err != nil {
		return nil, nil, err
	}
	if _, ok, err := set.Pointer(index.Pointer); err != nil || !ok {
		return nil, nil, err
	}
	rows, err := index.Open(set).Events(q)
	if errors.Is(err, index.ErrNoState) {
		return nil, nil, nil
	}
	return rows, set, err
}

type fact struct {
	index.EventRow
	rec any
}

// readFacts: the events with their records decoded (EventStreams.read's records).
func (h *Host) readFacts(handle string, q index.EventsQuery) ([]fact, error) {
	rows, set, err := h.readEvents(handle, q)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := make([]fact, 0, len(rows))
	for _, r := range rows {
		b, ok, err := set.Get(r.Record)
		if err != nil {
			return nil, err
		}
		var rec any
		if ok {
			rec, _ = cbor.Decode(b)
		}
		out = append(out, fact{r, rec})
	}
	return out, nil
}

// Roots: the keys an instance's head `grants` names root (rootsOf, router.ts:1850-1855; install.ts
// rootOf), its store read only; none when it has no store yet.
func (h *Host) Roots(handle string) []string {
	out := []string{}
	row, ok := h.Row(handle)
	if !ok || row.Store != h.o.Spec {
		return out
	}
	set, err := h.o.Store.Set(handle, true)
	if err != nil {
		return out
	}
	if _, ok, err := set.Pointer(index.Pointer); err != nil || !ok {
		return out
	}
	tree, ok, err := index.Open(set).Head("grants")
	if err != nil || !ok {
		return out
	}
	b, ok, err := set.Get(tree)
	if err != nil || !ok {
		return out
	}
	v, err := cbor.Decode(b)
	if err != nil {
		return out
	}
	g, _ := v.(map[string]any)
	if g == nil || g["kind"] != "grants" {
		return out
	}
	roles, _ := g["roles"].(map[string]any)
	root, _ := roles["root"].([]any)
	for _, k := range root {
		if b, ok := k.([]byte); ok {
			out = append(out, fmt.Sprintf("%x", b))
		}
	}
	return out
}

// followFact (router.ts:1004-1010): a fact from handle, with its place — `chain/tx/<txid>` → the holder
// map; an overlay's `<app>/topic/tx/<txid>` with verdict `admitted` → the gossip admit's number.
func (h *Host) followFact(handle string, rec map[string]any, place Place) {
	name, _ := rec["event"].(string)
	if m := reTxFact.FindStringSubmatch(name); m != nil {
		h.holdingFact(handle, m[1], rec["status"])
		return
	}
	if m := reOvFact.FindStringSubmatch(name); m != nil && rec["verdict"] == "admitted" {
		h.announceAdmitted(handle, m[2], rec["topics"], place)
	}
}

// ------------------------------------------------------------------ the announcement number (STATUS 4 Q2)
//
// Per instance, the place of the last overlay admission whose gossip `admit` the host is done with
// (host.db `announced`). With no libp2p (GH5: P2P is GH8's), an admission counts as done once it is
// followed — the planner's ruling on Q1.2 (router.ts:1051-1054) — so the number moves past it, unless
// the instance is held (from the top of its load until the load's catch-up has run).

type steak struct {
	topic string
}

// announceAdmitted (router.ts:1020-1028).
func (h *Host) announceAdmitted(handle, txid string, topics any, place Place) {
	steaks, ok := h.steaksOf(handle, txid, topics)
	if !ok {
		return
	}
	h.onAnnounceChain(handle, func() error {
		if !h.announceSteaks(handle, txid, steaks) {
			h.mu.Lock()
			h.announceHeld[handle] = true
			h.mu.Unlock()
			return nil
		}
		h.mu.Lock()
		held := h.announceHeld[handle]
		h.mu.Unlock()
		if !held {
			return h.announceAdvance(handle, place)
		}
		return nil
	})
}

// steaksOf (router.ts:1031-1042): a fact's `topics` → the topics to announce (a malformed one dropped
// with a line); false: no `topics`.
func (h *Host) steaksOf(handle, txid string, topics any) ([]steak, bool) {
	t, ok := topics.(map[string]any)
	if !ok || t == nil {
		return nil, false
	}
	out := []steak{}
	for _, topic := range jsKeys(t) {
		e, _ := t[topic].(map[string]any)
		if topic == "" || e == nil || !nums(e["outputsToAdmit"]) || !nums(e["coinsToRetain"]) {
			h.say(handle, fmt.Sprintf("gossip: %s admitted on %s: not {outputsToAdmit, coinsToRetain}: not announced", jsSlice8(txid), topic))
			continue
		}
		out = append(out, steak{topic: topic})
	}
	return out, true
}

// nums: an array of non-negative integers (or bigints).
func nums(v any) bool {
	a, ok := v.([]any)
	if !ok {
		return false
	}
	for _, x := range a {
		switch n := x.(type) {
		case int64:
			if n < 0 && n >= -(1<<53-1) {
				return false // a negative number (one beyond 2^53 decodes as a bigint: taken)
			}
		case uint64:
		case float64:
			if n < 0 || n != math.Trunc(n) || math.IsInf(n, 0) {
				return false
			}
		default:
			if _, big := x.(interface{ Sign() int }); !big {
				return false
			}
		}
	}
	return true
}

// announceSteaks (router.ts:1051-1071): with no libp2p (GH8's), every fact counts as done.
func (h *Host) announceSteaks(handle, txid string, _ []steak) bool {
	h.say(handle, fmt.Sprintf("gossip: %s admitted: this host runs no libp2p: not announced", jsSlice8(txid)))
	return true
}

// onAnnounceChain (router.ts:1074-1083): f after what is on the instance's announcement chain; Settled
// waits for it; its failure is a line.
func (h *Host) onAnnounceChain(handle string, f func() error) {
	h.mu.Lock()
	prev := h.announceTail[handle]
	mine := make(chan struct{})
	h.announceTail[handle] = mine
	h.mu.Unlock()
	h.track(func() {
		if prev != nil {
			<-prev
		}
		if err := f(); err != nil {
			h.say(handle, "gossip: "+err.Error())
		}
		close(mine)
		h.mu.Lock()
		if h.announceTail[handle] == mine {
			delete(h.announceTail, handle)
		}
		h.mu.Unlock()
	})
}

// announceAdvance (router.ts:1086-1092): the number to place, forward only.
func (h *Host) announceAdvance(handle string, place Place) error {
	row, ok := h.Row(handle)
	if !ok {
		return nil
	}
	if row.Announced != nil {
		if at, ok := placeOf(*row.Announced); ok && (place.S < at.S || (place.S == at.S && place.I <= at.I)) {
			return nil
		}
	}
	_, err := h.o.DB.SetAnnounced(handle, idOf(place))
	return err
}

// catchUpAnnouncements (router.ts:1104-1134): on the instance's announcement chain after its load;
// with no node (no libp2p: GH5) nothing is read or published, and the instance is no longer held.
func (h *Host) catchUpAnnouncements(l *Loaded) {
	handle := l.Row.Handle
	h.onAnnounceChain(handle, func() error {
		h.mu.Lock()
		delete(h.announceHeld, handle)
		h.mu.Unlock()
		return nil
	})
}

// placeOf / idOf: events.ts — an event's id `<s>.<i>.<thread>`.
func placeOf(id string) (Place, bool) {
	m := rePlace.FindStringSubmatch(id)
	if m == nil {
		return Place{}, false
	}
	s, err1 := strconv.ParseFloat(m[1], 64)
	i, err2 := strconv.ParseFloat(m[2], 64)
	c, err3 := cbor.Parse(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return Place{}, false
	}
	return Place{S: int64(s), I: int64(i), Thread: c}, true
}

func idOf(p Place) string {
	return fmt.Sprintf("%d.%d.%s", p.S, p.I, cbor.CID(p.Thread))
}
