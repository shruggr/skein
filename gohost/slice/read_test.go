package slice

import (
	"context"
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

// entry: one admitted arrival (kernel-app stage 4: an admitting step, `kernel.commit`, or the first,
// `kernel.genesis`): the settled step's CID, its kernel part (its door read in: a block of its own)
// with the route name of a ping's firing (`name`, from its thread's opening), and its position (the
// first step 0).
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

// entriesAfter: h's admitted arrivals at positions > after (the first step 0), oldest first, read
// from its settled steps in tick order.
func (e *env) entriesAfter(h string, after int64) []entry {
	e.t.Helper()
	var all []entry
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		for _, x := range ok(c.Op("events", map[string]any{"name": "kernel/step"})).([]any) {
			row := x.(map[string]any)
			st := row["record"].(map[string]any)
			m := ok(c.Op("get", st["kernel"].(cid.Cid))).(map[string]any)
			if m["method"] != "kernel.commit" && m["method"] != "kernel.genesis" {
				continue
			}
			if dc, isLink := m["door"].(cid.Cid); isLink {
				m["door"] = ok(c.Op("get", dc))
			}
			// A ping's firing names its route; an opening with no arrival map is none.
			arrival, _ := ok(c.Op("get", st["thread"].(cid.Cid))).(map[string]any)["arrival"].(map[string]any)
			if f, isPing := arrival["firing"].(map[string]any); isPing {
				m["name"] = f["name"]
			}
			all = append(all, entry{id: row["id"].(cid.Cid), m: m, pos: int64(len(all))})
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
