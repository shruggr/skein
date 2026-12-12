package slice

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// The readers. The instance and the node are read through the store readers by name on a view
// (store.Latest, store.Under, store.ReadStep, Get) — the test's business, not the binary's; the
// instance's own answers through its read rows over HTTP.

// view: fn on a store view of h (pool.Pool.View).
func (e *env) view(h string, fn func(s store.View)) {
	e.t.Helper()
	if err := e.h.Pool().View(context.Background(), h, func(s store.View) error { fn(s); return nil }); err != nil {
		e.t.Fatalf("view %s: %v", h, err)
	}
}

// getIn: the block c of s, decoded (nil: not there).
func getIn(t testing.TB, s store.Store, c cid.Cid) any {
	t.Helper()
	b, ok, err := s.Get(c.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil
	}
	v, err := dagcbor.Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// eventsIn: the facts of s that q names — {name} (one fact's versions) or {prefix} (every fact it
// starts), with `latest` only each name's newest — in version order, each {name, version: {tick, i},
// record: <decoded>, id: <the record's CID>} (the rows the kernel's old `events` op answered), read
// with store.Under.
func eventsIn(t testing.TB, s store.Store, q map[string]any) []any {
	t.Helper()
	name, exact := q["name"].(string)
	if !exact {
		name, _ = q["prefix"].(string)
	}
	fs, err := store.Under(s, name)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.FactAt
	for _, f := range fs {
		if exact && f.Name != name {
			continue
		}
		if n := len(out); q["latest"] == true && n > 0 && out[n-1].Name == f.Name {
			out[n-1] = f
			continue
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Tick < out[j].Tick || out[i].Tick == out[j].Tick && out[i].I < out[j].I
	})
	rows := []any{}
	for _, f := range out {
		rows = append(rows, map[string]any{"name": f.Name, "version": map[string]any{"tick": f.Tick, "i": f.I}, "record": getIn(t, s, f.Record), "id": f.Record})
	}
	return rows
}

// entry: one admitted arrival (kernel-app stage 4: an admitting step, `kernel.commit`, or the first,
// `kernel.genesis`): the settled step's CID, its kernel part (its door read in: a block of its own)
// with the route name of a ping's firing (`name`, from its thread's opening), and its position (the
// first step 0).
type entry struct {
	id  cid.Cid
	m   map[string]any
	req cid.Cid // the stored request record its arrival links (none: cid.Undef)
	pos int64
}

func (x entry) name() string {
	s, _ := x.m["name"].(string)
	return s
}
func (x entry) door() map[string]any { d, _ := x.m["door"].(map[string]any); return d }

// entriesAfter: h's admitted arrivals at positions > after (the first step 0), oldest first, read
// from its settled steps in tick order.
func (e *env) entriesAfter(h string, after int64) []entry {
	e.t.Helper()
	var all []entry
	e.view(h, func(s store.View) {
		for _, x := range eventsIn(e.t, s, map[string]any{"name": store.StepFact}) {
			row := x.(map[string]any)
			st, err := store.ReadStep(s, row["id"].(cid.Cid))
			if err != nil {
				e.t.Fatal(err)
			}
			m, _ := getIn(e.t, s, st.Kernel).(map[string]any)
			if m["method"] != "kernel.commit" && m["method"] != "kernel.genesis" {
				continue
			}
			if dc, isLink := m["door"].(cid.Cid); isLink {
				m["door"] = getIn(e.t, s, dc)
			}
			// A ping's firing names its route; an opening with no arrival map is none.
			opening, _ := getIn(e.t, s, st.Thread).(map[string]any)
			arrival, _ := opening["arrival"].(map[string]any)
			if f, isPing := arrival["firing"].(map[string]any); isPing {
				m["name"] = f["name"]
			}
			req, _ := st.Arrival["request"].(cid.Cid)
			all = append(all, entry{id: st.CID, m: m, req: req, pos: int64(len(all))})
		}
	})
	var out []entry
	for _, x := range all {
		if x.pos > after {
			out = append(out, x)
		}
	}
	return out
}

// get: one record of h's set.
func (e *env) getRec(h string, c cid.Cid) any {
	e.t.Helper()
	var v any
	e.view(h, func(s store.View) { v = getIn(e.t, s, c) })
	return v
}

// has: whether h's set holds the block c.
func (e *env) has(h string, c cid.Cid) bool {
	e.t.Helper()
	var b bool
	e.view(h, func(s store.View) {
		var err error
		if b, err = s.Has(c.Bytes()); err != nil {
			e.t.Fatal(err)
		}
	})
	return b
}

// row: one fact version as read.
type row struct {
	version version
	record  map[string]any
}

// version: a fact's version in an instance's event index — the step number that stated it and its
// position in that step.
type version struct {
	tick, i int64
}

func (e *env) eventsOf(h string, q map[string]any) []row {
	e.t.Helper()
	var out []row
	e.view(h, func(s store.View) {
		for _, x := range eventsIn(e.t, s, q) {
			m := x.(map[string]any)
			p := m["version"].(map[string]any)
			rec, _ := m["record"].(map[string]any)
			out = append(out, row{version{p["tick"].(int64), p["i"].(int64)}, rec})
		}
	})
	return out
}

// chainLatestUnder: the chain area's facts under prefix, each name once (its newest version).
func (e *env) chainLatestUnder(prefix string) []string {
	e.t.Helper()
	v, err := e.h.Store().ChainView()
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	lo := store.FactPrefix(prefix, false)
	hi := append(append([]byte(nil), lo...), 0xff)
	kvs, err := v.Keys(lo, hi, 0, false)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, kv := range kvs {
		n, _, err := store.ParseFactKey(kv.Key)
		if err != nil {
			e.t.Fatal(err)
		}
		if len(names) == 0 || names[len(names)-1] != n {
			names = append(names, n)
		}
	}
	return names
}

// events: every event of name in h's index, oldest first.
func (e *env) events(h, name string) []row { return e.eventsOf(h, map[string]any{"name": name}) }

// quiet: no queue left in the pool.
func (e *env) quiet() {
	e.t.Helper()
	eventually(e.t, 30*time.Second, "no queue left", func() bool { return e.h.Pool().Stats().Queues == 0 })
}

// payload: a request entry's payload (its request record read from h's set; nil for any other).
func (e *env) payload(h string, x entry) map[string]any {
	e.t.Helper()
	if !x.req.Defined() {
		return nil
	}
	r, _ := e.getRec(h, x.req).(map[string]any)
	p, _ := r["payload"].(map[string]any)
	return p
}

// ------------------------------------------------------------------ answers

// steakTopic: one topic's part of BRC-22's STEAK.
type steakTopic struct {
	OutputsToAdmit []int `json:"outputsToAdmit"`
	CoinsToRetain  []int `json:"coinsToRetain"`
	CoinsRemoved   []int `json:"coinsRemoved"`
}

type steak map[string]steakTopic

// empty: every topic's entry empty.
func (s steak) empty() bool {
	for _, x := range s {
		if len(x.OutputsToAdmit)+len(x.CoinsToRetain)+len(x.CoinsRemoved) > 0 {
			return false
		}
	}
	return len(s) > 0
}
