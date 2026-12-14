package kernel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The chain slice through the embedded kernel (plan-chain-slice-answers.md boundary 1-4, 6-9).

// sourcesOf: Peers.Source over se as the pool gives it — the chain area; no other name (no instance
// reads another).
func sourcesOf(se store.Engine) func(string) (store.View, error) {
	return func(name string) (store.View, error) {
		if name != store.ChainSource {
			return nil, nil
		}
		return se.ChainView()
	}
}

// lastStepKey: the key of a store's newest `kernel/step` fact (nil: none) — what a write that lands
// moves on.
func lastStepKey(s store.Store) []byte {
	kvs, _ := s.Keys(append([]byte("vkernel/step"), 0), append([]byte("vkernel/step"), 1), 1, true)
	if len(kvs) == 0 {
		return nil
	}
	return kvs[0].Key
}

// chainOn: a chain service on se (regtest), its module on the engine's runtime, started (block 0
// written).
func chainOn(t *testing.T, e *Engine, se store.Engine) *chain.Service {
	t.Helper()
	svc, err := chain.New(chain.Config{Store: se, Network: chain.Regtest, Runtime: e.rt})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return svc
}

// bootTxstatus: instance h from the default image with the chain app and the fixture app txstatus
// (its {image} call written), its due threads run.
func bootTxstatus(t *testing.T, k *Kernel, se store.Engine, h string) {
	t.Helper()
	given := map[string][]byte{}
	img := image(t, given, `{"install": ["../chain", "../txstatus"]}`)
	chainApp := walk(t, given, root+"/kernel-zig/test/boot/chain")
	app := walk(t, given, root+"/kernel-zig/test/call/txstatus")
	in := bootInput(given, img, map[string]any{"../chain": chainApp, "../txstatus": app}, h)
	w := mustWriter(t, se, h)
	if e, _, err := run(k, w, frame(t, map[string]any{"image": in}, time.Unix(1764547200, 0)), given, quiet, 4); err != nil || e.Step == nil {
		t.Fatalf("%+v %v", e, err)
	}
	runDue(t, k, w, quiet, 0)
}

// at: the time of the n-th arrival.
func at(n int64) time.Time { return time.Unix(1764547300+n, 0) }

func post(path string, body []byte) map[string]any { return request("POST", path, body) }

// THE PIN of the chain's facts layout (one writer, Go; one reader, the kernel): facts the Go chain
// service wrote, read by the embedded kernel with source `chain` — every version of one fact in
// order, its latest, a prefix — exactly as the service reads them back; a handle as source (an
// instance's that is there, or none) a malformed query, as the kernel's parsing refuses one (no
// instance reads another); every source id released when the call returns. Each read
// is one call: a read row whose program (next.wasm `srcevents`) reads with the row's `frame`.
// eventsWant: the kernel's refusal of a malformed `facts` query (kernel-zig/src/program.zig EVENTS_WANT).
const eventsWant = `facts: want {name: <a name> | prefix: <a name prefix>, after?: {tick, i}, limit?: <n > 0>, latest?: bool, source?: "chain"} (with the source, after: <a version: bytes>)`

func TestTheOneRead(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			ctx := context.Background()
			svc := chainOn(t, e, se)
			c := chaintest.New(t)
			for i := 0; i < 3; i++ {
				if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Empty()}); err != nil {
					t.Fatal(err)
				}
			}
			reads := map[string]map[string]any{
				"/all":    {"source": "chain", "name": chain.TipName},
				"/latest": {"source": "chain", "name": chain.TipName, "latest": true},
				"/heads":  {"source": "chain", "prefix": chain.HeightPrefix},
				"/b":      {"source": "b", "prefix": "x/"},
				"/nobody": {"source": "nobody", "name": "x"},
			}
			rows := []any{row}
			for _, p := range []string{"/all", "/latest", "/heads", "/b", "/nobody"} {
				rows = append(rows, map[string]any{"kind": "read", "path": p, "role": "anyone", "handler": "next.main.srcevents", "frame": reads[p]})
			}
			// /query: a read row with no frame: its query is the request body (dag-cbor), so it can
			// carry what a row's JSON cannot — `after`, a version's bytes.
			rows = append(rows, map[string]any{"kind": "read", "path": "/query", "role": "anyone", "handler": "next.main.srcevents"})
			k := newKernel(t, e)
			made(t, k, mustWriter(t, se, "a"), spec("a", rows, imagetest.Next(next)), quiet)
			made(t, k, mustWriter(t, se, "b"), spec("b", []any{row}), quiet)
			v := mustView(t, se, "a")
			defer v.Close()
			peers := Peers{Notify: quiet.Notify, Source: sourcesOf(se)}
			// seen: the read row at path's answer, {rows} or {error}.
			seenWith := func(path string, body []byte) map[string]any {
				t.Helper()
				r := pass(t, k, v, request("GET", path, body), at(0), peers)
				if r.Response == nil || r.Response.Status != 200 {
					t.Fatalf("%s: %+v", path, r)
				}
				if len(k.sources) != 0 {
					t.Fatalf("%d sources kept past the call", len(k.sources))
				}
				m, err := dagcbor.Map(r.Response.Body)
				if err != nil {
					t.Fatal(err)
				}
				return m
			}
			seen := func(path string) map[string]any { t.Helper(); return seenWith(path, nil) }
			listWith := func(path string, body []byte) []any {
				t.Helper()
				m := seenWith(path, body)
				l, ok := m["rows"].([]any)
				if !ok {
					t.Fatalf("%s: %v", path, m)
				}
				return l
			}
			list := func(path string) []any {
				t.Helper()
				m := seen(path)
				l, ok := m["rows"].([]any)
				if !ok {
					t.Fatalf("%s: %v", path, m)
				}
				return l
			}
			// sameFact: a row is the fact version r (name, version bytes, CID).
			sameFact := func(row any, r *chain.Record) map[string]any {
				t.Helper()
				m := asMap(t, row)
				ver := make([]byte, 8)
				for i := 0; i < 8; i++ {
					ver[7-i] = byte(r.Version >> (8 * i))
				}
				if m["name"] != r.Name || !bytes.Equal(m["version"].([]byte), ver) || !asCID(t, m["cid"]).Equals(r.CID) {
					t.Fatalf("%v, want %+v", m, r)
				}
				return m
			}
			// same: a dag-cbor fact (the tip): its record read as well.
			same := func(row any, r *chain.Record) {
				t.Helper()
				rec := asMap(t, sameFact(row, r)["record"])
				if rec["event"] != r.Name || rec["app"] != "chain" {
					t.Fatalf("%v, want %+v", rec, r)
				}
			}
			// The tip: block 0's (the chain's own, New), then one per header taken.
			want, err := svc.Versions(chain.TipName)
			if err != nil || len(want) != 4 {
				t.Fatalf("%d %v", len(want), err)
			}
			all := list("/all")
			if len(all) != 4 {
				t.Fatalf("%v", all)
			}
			for i := range all {
				same(all[i], want[i])
			}
			latest := list("/latest")
			if len(latest) != 1 {
				t.Fatalf("%v", latest)
			}
			same(latest[0], want[3])
			// Every version after the first: the three after it, in order.
			after := listWith("/query", dagcbor.MustEncode(map[string]any{"source": "chain", "name": chain.TipName, "after": asMap(t, all[0])["version"]}))
			if len(after) != 3 {
				t.Fatalf("after: %v", after)
			}
			for i := range after {
				same(after[i], want[i+1])
			}
			// Block 0 (chain/header/height/0000000000) and the three after it, read as any header is:
			// the fact names the header's block (bitcoin-block), no dag-cbor record.
			heads := list("/heads")
			if len(heads) != 4 {
				t.Fatalf("%v", heads)
			}
			for i, h := range heads {
				r, err := svc.Latest(chain.HeightName(uint32(i)))
				if err != nil {
					t.Fatal(err)
				}
				if !r.CID.Equals(chain.HeaderCID(hashAt(t, svc, uint32(i)))) {
					t.Fatalf("height %d names %s", i, r.CID)
				}
				if m := sameFact(h, r); m["record"] != nil {
					t.Fatalf("a header fact handed a record: %v", m)
				}
			}
			// A handle is no source: b, an instance that is there, and nobody, alike — the query's shape.
			for _, p := range []string{"/b", "/nobody"} {
				if m := seen(p); m["error"] != eventsWant {
					t.Fatalf("%s: %v, want the query's shape", p, m)
				}
			}
		})
	})
}

// The fixture app txstatus (kernel-zig/test/call/txstatus) over the chain app through the embedded
// kernel: a submit's call runs the chain app's check chain.beef (the chain's one host function,
// chain.check: the chain module run by the host); the half it kept rides its write (Entered.Half). A
// second spend of an output another instance's unproven spend of it holds, its call made before that
// spend was written: both written, no rerun (the chain refuses no unproven rival). Two calls made at
// one tip reading different facts both write (design 2b-2). Following: the admitting step stated the
// follow fact chain/tx/<txid> (the BEEF, typed: read back as the BEEF object); after a proof the
// chain's proof message (POST /chain/proof/<txid>/<v>, the BUMP the chain holds, as the chain-status
// service enters it) is checked by the chain app's check with the chain and its handler restates the
// follow fact; txstatus's `on` records it; the same message again is its thread.
func TestSubmitAndFollow(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			ctx := context.Background()
			svc := chainOn(t, e, se)
			c := chaintest.New(t)
			f := c.Fund(3)
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(f)}); err != nil {
				t.Fatal(err)
			}
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			d, x := c.Spend(f, 1, 900, nil), c.Spend(f, 2, 900, nil)
			ba, bb, bd, bx := chaintest.BEEF(t, a), chaintest.BEEF(t, b), chaintest.BEEF(t, d), chaintest.BEEF(t, x)
			k := newKernel(t, e)
			bootTxstatus(t, k, se, "ts")
			bootTxstatus(t, k, se, "other")
			peers := Peers{Notify: quiet.Notify, Source: sourcesOf(se), ChainCheck: func(v []byte, pending *store.ChainPart) ([]byte, *store.ChainPart, error) {
				return svc.Check(ctx, v, pending)
			}}
			ts, other := mustWriter(t, se, "ts"), mustWriter(t, se, "other")
			// viewPass: a call over a view of h (the pool's view pass): its answer, a step built, and
			// the arrival's bytes.
			type viewPass struct {
				Entered
				in []byte
			}
			view := func(k *Kernel, h string, arrival any, n int64) viewPass {
				t.Helper()
				v := mustView(t, se, h)
				defer v.Close()
				in := frame(t, arrival, at(n))
				r, err := k.Enter(v, in, nil, peers)
				if err != nil || r.Step == nil {
					t.Fatalf("no step: %+v %v %v", r, refusalOf(r.Response), err)
				}
				return viewPass{r, in}
			}
			// job: a view pass's write on the writer w, as the pool's job makes it (pool.Pool.Enter):
			// written; refused (a read changed) → the call again on the writer, the same bytes, and
			// how often it ran again.
			job := func(k *Kernel, w store.Writer, p viewPass) (Entered, int) {
				t.Helper()
				err := write(w, p.Entered)
				if err == nil {
					return p.Entered, 0
				}
				if !errors.Is(err, store.ErrRefused) {
					t.Fatal(err)
				}
				e, n, err := run(k, w, p.in, nil, peers, 3)
				if err != nil {
					t.Fatal(err)
				}
				return e, n + 1
			}
			tipOf := func(h string) []byte {
				v := mustView(t, se, h)
				defer v.Close()
				return lastStepKey(v)
			}
			// a's call on the other instance (its own kernel, k2); b's call on ts, both spending f:0. a is
			// written first; b's write lands too: no rerun (an unproven rival is no refusal).
			k2 := newKernel(t, e)
			ra := view(k2, "other", post("/txstatus/submit", ba), 2)
			rb := view(k, "ts", post("/txstatus/submit", bb), 1)
			if wa, n := job(k2, other, ra); n != 0 || wa.Half == nil {
				t.Fatalf("a's write: %d reruns, half %+v", n, wa.Half)
			}
			if wb, n := job(k, ts, rb); n != 0 || wb.Half == nil {
				t.Fatalf("b's write: %d reruns, half %+v", n, wb.Half)
			}
			// Each half carried its transaction's block; the chain holds both.
			for _, x := range []struct {
				p  viewPass
				tx *transaction.Transaction
			}{{ra, a}, {rb, b}} {
				carried := false
				for _, kv := range x.p.Half.Blocks {
					carried = carried || bytes.Equal(kv.Key, chain.TxCID(*x.tx.TxID()).Bytes())
				}
				if !carried {
					t.Fatalf("%s's half: %+v", x.tx.TxID(), x.p.Half)
				}
				if _, err := svc.Tx(ctx, *x.tx.TxID()); err != nil {
					t.Fatalf("the chain does not hold %s: %v", x.tx.TxID(), err)
				}
			}
			// Two calls made at one tip, reading different facts (two transactions): both written,
			// neither refused (design 2b-2: a write between a call and its write is no condition).
			rd, rx := view(k, "ts", post("/txstatus/submit", bd), 4), view(k, "ts", post("/txstatus/submit", bx), 5)
			if _, n := job(k, ts, rd); n != 0 {
				t.Fatalf("d: %d reruns", n)
			}
			tip := tipOf("ts")
			if _, n := job(k, ts, rx); n != 0 || bytes.Equal(tipOf("ts"), tip) {
				t.Fatalf("x: %d reruns", n)
			}
			runDue(t, k, ts, peers, 0)

			read := func(n int64) map[string]any {
				t.Helper()
				v := mustView(t, se, "ts")
				defer v.Close()
				r := pass(t, k, v, request("GET", "/txstatus/tx/"+d.TxID().String(), nil), at(n), peers)
				if r.Response == nil || r.Response.Status != 200 {
					t.Fatalf("%+v", r)
				}
				body, err := dagcbor.Decode(r.Response.Body)
				if err != nil {
					t.Fatal(err)
				}
				return asMap(t, body)
			}
			// The follow fact: one statement, the BEEF typed (read back as the BEEF object).
			if fs, err := store.Under(mustView(t, se, "ts"), store.ChainTxPrefix+d.TxID().String()); err != nil || len(fs) != 1 {
				t.Fatalf("%d %v", len(fs), err)
			}
			if got := read(7); got["submitted"] != true || got["followed"] != "beef" || got["heard"] != nil {
				t.Fatalf("%v", got)
			}
			// Mined: the header, then the proof (its fact chain/proof/tx/<d> stated); the proof message
			// entered as the chain-status service enters it.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(d)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *d.TxID(), d.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			pf, err := svc.Latest(chain.ProofTxName(*d.TxID()))
			if err != nil || pf == nil {
				t.Fatalf("no proof fact: %v", err)
			}
			bump, err := svc.Bump(ctx, *d.TxID())
			if err != nil || bump == nil {
				t.Fatalf("no BUMP: %v", err)
			}
			msg := post(fmt.Sprintf("/chain/proof/%s/%d", d.TxID(), pf.Version), bump)
			if r := enter(t, k, ts, msg, at(10), peers); r.Step == nil {
				t.Fatalf("%+v %v", r, refusalOf(r.Response))
			}
			runDue(t, k, ts, peers, 0)
			if fs, err := store.Under(mustView(t, se, "ts"), store.ChainTxPrefix+d.TxID().String()); err != nil || len(fs) != 2 {
				t.Fatalf("the follow fact after the proof: %d %v", len(fs), err)
			}
			if got := read(11); got["followed"] != "beef" || got["heard"] != "beef" {
				t.Fatalf("%v", got)
			}
			// The same message again: its thread, nothing written.
			if again := enter(t, k, ts, msg, at(12), peers); again.Step != nil || again.Response != nil || !again.Thread.Defined() {
				t.Fatalf("%+v", again)
			}
		})
	})
}

// hashAt: the hash of our best chain's header at a height.
func hashAt(t *testing.T, svc *chain.Service, height uint32) chainhash.Hash {
	t.Helper()
	b, err := svc.HeaderAt(height)
	if err != nil || len(b) != 80 {
		t.Fatalf("no header at %d: %v", height, err)
	}
	return chainhash.DoubleHashH(b)
}
