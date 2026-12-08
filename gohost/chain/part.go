package chain

import (
	"context"
	"errors"
	"fmt"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
)

// Module: the kernel's `skein_chain` export on a pooled kernel with nothing open (pool.Pool.Chain):
// a frame {op, v} → its answer {ok} | {refused} (kernel-zig/src/chain_peer.zig).
type Module func(ctx context.Context, frame []byte) ([]byte, error)

// What the module decided (module.Part), as it comes over the wire.
type part struct {
	writes    []write
	relied    []reliance
	blocks    []store.KV
	broadcast []Handoff
}

// write: a new version of name over base (the latest version the module read: 0 none; was its
// record CID), its record cid.
type write struct {
	name string
	base uint64
	was  *cid.Cid
	cid  cid.Cid
}

// reliance: the fact name still at version (0: no fact) holding cid.
type reliance struct {
	name    string
	version uint64
	cid     *cid.Cid
}

// Handoff: a transaction to hand to the broadcaster once the write that made its status is saved,
// and that status fact's version (a hand-off is made once per (txid, version)).
type Handoff struct {
	Txid    chainhash.Hash
	Version uint64
}

// ErrAnswer: the module answered what it never answers (the host's or the kernel's defect).
var ErrAnswer = errors.New("chain: the module's answer")

func bad(what string, x any) error { return fmt.Errorf("%w: %s: %v", ErrAnswer, what, x) }

func asUint(x any) (uint64, bool) {
	switch n := x.(type) {
	case int64:
		return uint64(n), n >= 0
	case uint64:
		return n, true
	}
	return 0, false
}

func asHash(x any) (chainhash.Hash, bool) {
	b, ok := x.([]byte)
	if !ok || len(b) != 32 {
		return chainhash.Hash{}, false
	}
	var h chainhash.Hash
	copy(h[:], b)
	return h, true
}

func asList(x any) []any { l, _ := x.([]any); return l }

// partOf: a part's wire map.
func partOf(x any) (*part, error) {
	m, ok := x.(map[string]any)
	if !ok {
		return nil, bad("a part", x)
	}
	p := &part{}
	for _, w := range asList(m["writes"]) {
		f, _ := w.(map[string]any)
		name, _ := f["name"].(string)
		base, ok1 := asUint(f["base"])
		c, ok2 := f["cid"].(cid.Cid)
		if name == "" || !ok1 || !ok2 {
			return nil, bad("a write", w)
		}
		x := write{name: name, base: base, cid: c}
		if was, ok := f["was"].(cid.Cid); ok {
			x.was = &was
		}
		if (x.was != nil) != (base > 0) {
			return nil, bad("a write's base", w)
		}
		p.writes = append(p.writes, x)
	}
	for _, r := range asList(m["relied"]) {
		f, _ := r.(map[string]any)
		name, _ := f["name"].(string)
		v, ok := asUint(f["version"])
		if name == "" || !ok {
			return nil, bad("a reliance", r)
		}
		x := reliance{name: name, version: v}
		if c, ok := f["cid"].(cid.Cid); ok {
			x.cid = &c
		}
		if (x.cid != nil) != (v > 0) {
			return nil, bad("a reliance's version", r)
		}
		p.relied = append(p.relied, x)
	}
	for _, b := range asList(m["blocks"]) {
		f, _ := b.(map[string]any)
		c, ok1 := f["cid"].(cid.Cid)
		bs, ok2 := f["bytes"].([]byte)
		if !ok1 || !ok2 {
			return nil, bad("a block", b)
		}
		got, err := c.Prefix().Sum(bs)
		if err != nil || !got.Equals(c) {
			return nil, bad("a block's bytes do not hash to its CID", c)
		}
		p.blocks = append(p.blocks, store.KV{Key: c.Bytes(), Value: bs})
	}
	for _, h := range asList(m["broadcast"]) {
		f, _ := h.(map[string]any)
		t, ok1 := asHash(f["txid"])
		v, ok2 := asUint(f["version"])
		if !ok1 || !ok2 {
			return nil, bad("a hand-off", h)
		}
		p.broadcast = append(p.broadcast, Handoff{t, v})
	}
	return p, nil
}

// link: a fact key's value, the record's CID as dag-cbor (tag 42).
func link(c cid.Cid) []byte { return dagcbor.MustEncode(c) }

// chainPart: the part as the store's conditions (plan-chain-module.md 5.2.7; the old txn.rely and
// txn.emit): a fact write (name, base b, record c), the first of its name in the part — the base
// still the latest (store.FactKey(name, b) holds the record read, when b > 0; store.FactKey(name, b+1) absent or
// already this very record: the same write made twice, an idempotent restatement); a further write of
// the same name — its key absent; a reliance (name, v, c) — store.FactKey(name, v) holds c (v > 0) and
// store.FactKey(name, v+1) is absent. The blocks once each. Nothing else is a condition. The names it
// writes, for Fired.
func (p *part) chainPart() (store.ChainPart, []string) {
	var out store.ChainPart
	var names []string
	seen := map[string]uint64{} // name → the next version a further write of it takes
	for _, w := range p.writes {
		if next, ok := seen[w.name]; ok {
			k := store.FactKey(w.name, next)
			out.Conds = append(out.Conds, store.Cond{Key: k, Absent: true})
			out.Puts = append(out.Puts, store.KV{Key: k, Value: link(w.cid)})
			seen[w.name] = next + 1
			continue
		}
		if w.base > 0 {
			out.Conds = append(out.Conds, store.Cond{Key: store.FactKey(w.name, w.base), Want: link(*w.was)})
		}
		k := store.FactKey(w.name, w.base+1)
		out.Conds = append(out.Conds, store.Cond{Key: k, Absent: true, Want: link(w.cid)})
		out.Puts = append(out.Puts, store.KV{Key: k, Value: link(w.cid)})
		seen[w.name] = w.base + 2
		names = append(names, w.name)
	}
	for _, r := range p.relied {
		if r.version > 0 {
			out.Conds = append(out.Conds, store.Cond{Key: store.FactKey(r.name, r.version), Want: link(*r.cid)})
		}
		out.Conds = append(out.Conds, store.Cond{Key: store.FactKey(r.name, r.version+1), Absent: true})
	}
	done := map[string]bool{}
	for _, b := range p.blocks {
		if !done[string(b.Key)] {
			done[string(b.Key)] = true
			out.Blocks = append(out.Blocks, b)
		}
	}
	return out, names
}

// The module's public methods' answers.

// HeadersResult: what a run of headers did: headers added, replaced (a heavier branch from below our
// tip), already known, ignored (a branch no heavier); the tip after it.
type HeadersResult struct {
	Added, Replaced, Known, Ignored int
	Tip                             uint32
}

type takenHeader struct {
	height     uint32
	hash, root chainhash.Hash
	time, bits uint32
}

type rootAt struct {
	height uint32
	root   chainhash.Hash
}

// owed: the follow-on a header write owes (the roots replaced and taken).
type owed struct{ replaced, taken []rootAt }

func (o owed) empty() bool { return len(o.replaced) == 0 && len(o.taken) == 0 }

func rootsValue(rs []rootAt) []any {
	out := make([]any, len(rs))
	for i, r := range rs {
		out[i] = map[string]any{"height": uint64(r.height), "root": append([]byte(nil), r.root[:]...)}
	}
	return out
}

func (o owed) value() map[string]any {
	return map[string]any{"replaced": rootsValue(o.replaced), "taken": rootsValue(o.taken)}
}

func rootsOf(x any) ([]rootAt, error) {
	var out []rootAt
	for _, r := range asList(x) {
		f, _ := r.(map[string]any)
		h, ok1 := asUint(f["height"])
		root, ok2 := asHash(f["root"])
		if !ok1 || !ok2 || h > 1<<32-1 {
			return nil, bad("a root", r)
		}
		out = append(out, rootAt{uint32(h), root})
	}
	return out, nil
}

func owedOf(x any) (owed, error) {
	m, ok := x.(map[string]any)
	if !ok {
		return owed{}, bad("owed", x)
	}
	r, err := rootsOf(m["replaced"])
	if err != nil {
		return owed{}, err
	}
	t, err := rootsOf(m["taken"])
	return owed{r, t}, err
}

type headersAnswer struct {
	result  HeadersResult
	part    *part
	owed    owed
	headers []takenHeader
}

// Refusal: the module's refusal (the chain's word): the HTTP status, the code, why.
type Refusal struct {
	Status int
	Code   string
	Reason string
}

func (r *Refusal) Error() string { return fmt.Sprintf("chain: %d %s: %s", r.Status, r.Code, r.Reason) }

// call: one public method → its `ok` value, or the module's refusal.
func call(ctx context.Context, m Module, op string, v map[string]any) (map[string]any, *Refusal, error) {
	if m == nil {
		return nil, nil, errors.New("chain: the module is not started (Service.Start)")
	}
	b, err := m(ctx, dagcbor.MustEncode(map[string]any{"op": op, "v": v}))
	if err != nil {
		return nil, nil, err
	}
	a, err := dagcbor.Map(b)
	if err != nil {
		return nil, nil, bad(op, err)
	}
	if x, ok := a["refused"].(map[string]any); ok {
		st, _ := asUint(x["status"])
		code, _ := x["code"].(string)
		reason, _ := x["reason"].(string)
		return nil, &Refusal{int(st), code, reason}, nil
	}
	ok, isMap := a["ok"].(map[string]any)
	if !isMap {
		return nil, nil, bad(op, a)
	}
	return ok, nil, nil
}

func headersOf(ok map[string]any) (*headersAnswer, error) {
	res, _ := ok["result"].(map[string]any)
	n := func(k string) int { x, _ := asUint(res[k]); return int(x) }
	tip, _ := asUint(res["tip"])
	a := &headersAnswer{result: HeadersResult{Added: n("added"), Replaced: n("replaced"), Known: n("known"), Ignored: n("ignored"), Tip: uint32(tip)}}
	var err error
	if a.part, err = partOf(ok["part"]); err != nil {
		return nil, err
	}
	if a.owed, err = owedOf(ok["owed"]); err != nil {
		return nil, err
	}
	for _, h := range asList(ok["headers"]) {
		f, _ := h.(map[string]any)
		ht, ok1 := asUint(f["height"])
		hash, ok2 := asHash(f["hash"])
		root, ok3 := asHash(f["root"])
		t, ok4 := asUint(f["time"])
		bits, ok5 := asUint(f["bits"])
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return nil, bad("a header taken", h)
		}
		a.headers = append(a.headers, takenHeader{uint32(ht), hash, root, uint32(t), uint32(bits)})
	}
	return a, nil
}
