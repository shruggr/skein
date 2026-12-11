package slice

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
)

// The readers. The instance and the node are read through the pool's view ops (`tip`, `get`,
// `events`, `delivered`, `has`, `head`) — the test's business, not the binary's; the instance's
// own answers through its read rows over HTTP.

func okv(t testing.TB) func(kernel.Reply, error) any {
	return func(r kernel.Reply, err error) any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if r.Error != "" {
			t.Fatalf("frame error %q", r.Error)
		}
		x, err := r.Value()
		if err != nil {
			t.Fatal(err)
		}
		return x
	}
}

// view: fn on a view of h.
func (e *env) view(h string, fn func(c *pool.Call, ok func(kernel.Reply, error) any)) {
	e.t.Helper()
	ok := okv(e.t)
	if err := e.h.Pool().View(context.Background(), h, func(c *pool.Call) error { fn(c, ok); return nil }); err != nil {
		e.t.Fatalf("view %s: %v", h, err)
	}
}

// entry: one log entry, decoded, with its CID and its position in the log (the genesis 0).
type entry struct {
	id  cid.Cid
	m   map[string]any
	pos int64
}
func (x entry) name() string {
	s, _ := x.m["name"].(string)
	return s
}
func (x entry) door() map[string]any { d, _ := x.m["door"].(map[string]any); return d }

// entriesAfter: h's log entries at positions > after (the genesis 0), oldest first, read from the
// tip back by `prev` to the genesis; and the chain is checked: each entry's prev is the one before,
// the first names none.
func (e *env) entriesAfter(h string, after int64) []entry {
	e.t.Helper()
	var all []entry
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		tip := ok(c.Op("tip", nil))
		for tip != nil {
			m := ok(c.Op("get", tip.(cid.Cid))).(map[string]any)
			if dc, isLink := m["door"].(cid.Cid); isLink { // the door: a block of its own (stage 4)
				m["door"] = ok(c.Op("get", dc))
			}
			all = append(all, entry{id: tip.(cid.Cid), m: m})
			tip = m["prev"]
		}
	})
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	var out []entry
	for i := range all {
		all[i].pos = int64(i)
		if i > 0 && !reflect.DeepEqual(all[i].m["prev"], all[i-1].id) || i == 0 && all[i].m["prev"] != nil {
			e.t.Fatalf("%s: the log is not one chain at position %d", h, i)
		}
		if all[i].pos > after {
			out = append(out, all[i])
		}
	}
	return out
}

// get: one record of h's set.
func (e *env) getRec(h string, c cid.Cid) any {
	e.t.Helper()
	var v any
	e.view(h, func(call *pool.Call, ok func(kernel.Reply, error) any) { v = ok(call.Op("get", c)) })
	return v
}

// has: whether h's set holds the block c.
func (e *env) has(h string, c cid.Cid) bool {
	e.t.Helper()
	var v any
	e.view(h, func(call *pool.Call, ok func(kernel.Reply, error) any) { v = ok(call.Op("has", c)) })
	b, _ := v.(bool)
	return b
}

// row: one row of the `events` op.
type row struct {
	version version
	record  map[string]any
}

// version: a fact's version in an instance's event index — the step number that stated it and its
// position in that step.
type version struct {
	tick, i int64
}

func versionOf(x any) (version, bool) {
	m, ok := x.(map[string]any)
	if !ok || len(m) != 2 {
		return version{}, false
	}
	tick, okt := m["tick"].(int64)
	i, oki := m["i"].(int64)
	return version{tick, i}, okt && oki
}

func (e *env) eventsOf(h string, q map[string]any) []row {
	e.t.Helper()
	var out []row
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		v := ok(c.Op("events", q))
		if v == nil {
			return
		}
		for _, x := range v.([]any) {
			m := x.(map[string]any)
			p, _ := versionOf(m["version"])
			rec, _ := m["record"].(map[string]any)
			out = append(out, row{p, rec})
		}
	})
	return out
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
	c, ok := x.m["request"].(cid.Cid)
	if !ok {
		return nil
	}
	r, _ := e.getRec(h, c).(map[string]any)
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
