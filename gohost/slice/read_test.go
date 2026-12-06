package slice

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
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

// entry: one log entry, decoded, with its CID.
type entry struct {
	id cid.Cid
	m  map[string]any
}

func (x entry) n() int64 { n, _ := x.m["n"].(int64); return n }
func (x entry) name() string {
	s, _ := x.m["name"].(string)
	return s
}
func (x entry) door() map[string]any { d, _ := x.m["door"].(map[string]any); return d }

// entriesAfter: h's log entries with n > after, oldest first; and the chain is checked: each
// entry's prev is the one before and n rises by one.
func (e *env) entriesAfter(h string, after int64) []entry {
	e.t.Helper()
	var out []entry
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		tip := ok(c.Op("tip", nil))
		for tip != nil {
			m := ok(c.Op("get", tip.(cid.Cid))).(map[string]any)
			x := entry{tip.(cid.Cid), m}
			if x.n() <= after {
				break
			}
			out = append(out, x)
			tip = m["prev"]
		}
	})
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	for i := range out {
		if i > 0 && (out[i].n() != out[i-1].n()+1 || !reflect.DeepEqual(out[i].m["prev"], out[i-1].id)) {
			e.t.Fatalf("%s: the log is not one chain at n %d", h, out[i].n())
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
	place  pool.Place
	record map[string]any
}

func placeOf(x any) (pool.Place, bool) {
	m, ok := x.(map[string]any)
	if !ok {
		return pool.Place{}, false
	}
	s, oks := m["s"].(int64)
	i, oki := m["i"].(int64)
	th, okt := m["thread"].(cid.Cid)
	return pool.Place{S: s, I: i, Thread: th}, oks && oki && okt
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
			p, _ := placeOf(m["place"])
			rec, _ := m["record"].(map[string]any)
			out = append(out, row{p, rec})
		}
	})
	return out
}

// events: every event of name in h's index, oldest first.
func (e *env) events(h, name string) []row { return e.eventsOf(h, map[string]any{"name": name}) }

// fact: the latest event of name in h's index (nil: none).
func (e *env) fact(h, name string) *row {
	e.t.Helper()
	rs := e.eventsOf(h, map[string]any{"name": name, "latest": true})
	if len(rs) == 0 {
		return nil
	}
	return &rs[len(rs)-1]
}

// verdict: the overlay's latest verdict on tx in h ("" none), and its place.
func (e *env) verdict(h string, tx *transaction.Transaction) (string, pool.Place) {
	e.t.Helper()
	r := e.fact(h, "overlay/topic/tx/"+hexID(tx))
	if r == nil {
		return "", pool.Place{}
	}
	v, _ := r.record["verdict"].(string)
	return v, r.place
}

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

// output: one output of a lookup's output-list.
type output struct {
	Beef        []int `json:"beef"`
	OutputIndex int   `json:"outputIndex"`
}

func lookupOf(t testing.TB, r reply) []output {
	t.Helper()
	var a struct {
		Type    string   `json:"type"`
		Outputs []output `json:"outputs"`
	}
	if r.status != 200 || json.Unmarshal(r.body, &a) != nil || a.Type != "output-list" {
		t.Fatalf("want an output-list, got %s", r)
	}
	return a.Outputs
}
