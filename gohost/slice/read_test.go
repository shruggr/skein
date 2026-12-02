package slice

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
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

// tipN: the n of h's last log entry (-1: none).
func (e *env) tipN(h string) int64 {
	e.t.Helper()
	n := int64(-1)
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		if tip := ok(c.Op("tip", nil)); tip != nil {
			n = ok(c.Op("get", tip.(cid.Cid))).(map[string]any)["n"].(int64)
		}
	})
	return n
}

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
	place  chain.Place
	record map[string]any
}

func placeOf(x any) (chain.Place, bool) {
	m, ok := x.(map[string]any)
	if !ok {
		return chain.Place{}, false
	}
	s, oks := m["s"].(int64)
	i, oki := m["i"].(int64)
	th, okt := m["thread"].(cid.Cid)
	return chain.Place{S: s, I: i, Thread: th}, oks && oki && okt
}

func less(a, b chain.Place) bool { return a.S < b.S || a.S == b.S && a.I < b.I }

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
func (e *env) verdict(h string, tx *transaction.Transaction) (string, chain.Place) {
	e.t.Helper()
	r := e.fact(h, "overlay/topic/tx/"+hexID(tx))
	if r == nil {
		return "", chain.Place{}
	}
	v, _ := r.record["verdict"].(string)
	return v, r.place
}

// delivered: h's marker for the overlay's callback (nil: nothing delivered).
func (e *env) delivered(h string) *chain.Place {
	e.t.Helper()
	var p *chain.Place
	e.view(h, func(c *pool.Call, ok func(kernel.Reply, error) any) {
		if x, good := placeOf(ok(c.Op("delivered", map[string]any{"name": callback}))); good {
			p = &x
		}
	})
	return p
}

// addr: h's watcher address at the node.
func addr(h string) string { return chain.WatchAddress(h, callback) }

// nodeEvents: the node's events for h's watcher, oldest first.
func (e *env) nodeEvents(h string) []row { return e.events(node, addr(h)) }

// doors: the places of h's log entries that logged a node event, in log order.
func (e *env) doors(h string) []chain.Place {
	e.t.Helper()
	var out []chain.Place
	for _, x := range e.entriesAfter(h, -1) {
		if x.name() == callback {
			if p, ok := placeOf(x.door()["place"]); ok {
				out = append(out, p)
			}
		}
	}
	return out
}

// settle: WaitLatest of h's address within d.
func (e *env) settle(h string, d time.Duration) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	if _, err := e.h.Deliver().WaitLatest(ctx, addr(h)); err != nil {
		e.t.Fatalf("%s: %v", addr(h), err)
	}
}

// exactly: h's log holds every node event of its address once, in the node's order, and its
// marker is the last (none: nothing delivered, no event).
func (e *env) exactly(h string) {
	e.t.Helper()
	e.settle(h, 5*time.Minute)
	want := e.nodeEvents(h)
	got := e.doors(h)
	if len(got) != len(want) {
		e.t.Fatalf("%s: logged %d events, the node holds %d", h, len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i].place {
			e.t.Fatalf("%s: event %d logged at %v, the node's is at %v", h, i, got[i], want[i].place)
		}
	}
	m := e.delivered(h)
	switch {
	case len(want) == 0 && m != nil:
		e.t.Fatalf("%s: a marker %v with no event", h, *m)
	case len(want) > 0 && (m == nil || *m != want[len(want)-1].place):
		e.t.Fatalf("%s: marker %v, the node's last %v", h, m, want[len(want)-1].place)
	}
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

// registers: the payloads of the node's register arrivals among es.
func (e *env) registers(es []entry) []map[string]any {
	e.t.Helper()
	var out []map[string]any
	for _, x := range es {
		if p := e.payload(node, x); p != nil && p["path"] == "/chain/register" {
			out = append(out, p)
		}
	}
	return out
}

// ------------------------------------------------------------------ answers

// steakTopic: one topic's part of BRC-22's STEAK.
type steakTopic struct {
	OutputsToAdmit []int `json:"outputsToAdmit"`
	CoinsToRetain  []int `json:"coinsToRetain"`
	CoinsRemoved   []int `json:"coinsRemoved"`
}

type steak map[string]steakTopic

func steakOf(t testing.TB, r reply) steak {
	t.Helper()
	if r.status != 200 || r.typ != "application/json" {
		t.Fatalf("want a STEAK, got %s (%s)", r, r.typ)
	}
	var s steak
	if err := json.Unmarshal(r.body, &s); err != nil {
		t.Fatalf("the STEAK %s: %v", r.body, err)
	}
	return s
}

func (s steak) admits(topic string, out ...int) bool {
	got := s[topic].OutputsToAdmit
	if len(got) != len(out) {
		return false
	}
	for i := range got {
		if got[i] != out[i] {
			return false
		}
	}
	return true
}

// empty: every topic's entry empty.
func (s steak) empty() bool {
	for _, x := range s {
		if len(x.OutputsToAdmit)+len(x.CoinsToRetain)+len(x.CoinsRemoved) > 0 {
			return false
		}
	}
	return len(s) > 0
}

// errorOf: the host's error body.
type hostError struct {
	Status      string `json:"status"`
	Code        string `json:"code"`
	Description string `json:"description"`
}

func errorOf(t testing.TB, r reply, status int, code string) hostError {
	t.Helper()
	var h hostError
	if r.status != status || json.Unmarshal(r.body, &h) != nil || h.Status != "error" || h.Code != code {
		t.Fatalf("want %d %s, got %s", status, code, r)
	}
	return h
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

func bytesOf(xs []int) []byte {
	b := make([]byte, len(xs))
	for i, x := range xs {
		b[i] = byte(x)
	}
	return b
}

// verifyBEEF: the BEEF verifies with go-sdk against the test's own headers (the BUMPs' roots and
// the subject's scripts and signatures back to proven parents); its subject is returned.
func (e *env) verifyBEEF(b []byte) *transaction.Transaction {
	e.t.Helper()
	ctx := context.Background()
	bf, err := transaction.NewBeefFromBytes(b)
	if err != nil {
		e.t.Fatalf("the BEEF does not parse: %v", err)
	}
	if ok, err := bf.Verify(ctx, e.tr, false); !ok || err != nil {
		e.t.Fatalf("the BEEF does not verify against the test's headers: %v %v", ok, err)
	}
	tx, err := transaction.NewTransactionFromBEEF(b)
	if err != nil {
		e.t.Fatal(err)
	}
	if ok, err := spv.Verify(ctx, tx, e.tr, nil); !ok || err != nil {
		e.t.Fatalf("spv.Verify of %s: %v %v", tx.TxID(), ok, err)
	}
	return tx
}

// sameTx: the transaction a has b's bytes.
func sameTx(a, b *transaction.Transaction) bool { return bytes.Equal(a.Bytes(), b.Bytes()) }
