package kernel

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The chain slice through the embedded kernel (plan-chain-slice-answers.md boundary 1-4, 6-9).

// sourcesOf: Peers.Source over se as the pool gives it — the chain, or an instance (store.Made).
func sourcesOf(se store.Engine) func(string) (store.View, error) {
	return func(name string) (store.View, error) {
		v, err := store.Source(se, name)
		if err != nil || name == store.ChainSource {
			return v, err
		}
		if ok, err := store.Made(v); err != nil || !ok {
			v.Close()
			return nil, err
		}
		return v, nil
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

// bootTxstatus: instance h from the default image with the fixture app txstatus (its {image} call
// written), its due threads run.
func bootTxstatus(t *testing.T, k *Kernel, se store.Engine, h string) {
	t.Helper()
	given := map[string][]byte{}
	img := image(t, given, `{"install": ["../txstatus"]}`)
	app := walk(t, given, root+"/kernel-zig/test/call/txstatus")
	in := bootInput(given, img, map[string]any{"../txstatus": app}, h)
	w := mustWriter(t, se, h)
	if e, _, err := run(k, w, frame(t, map[string]any{"image": in}, time.Unix(1764547200, 0)), given, quiet, 4); err != nil || e.Step == nil {
		t.Fatalf("%+v %v", e, err)
	}
	runDue(t, k, w, quiet, 0)
}

// at: the time of the n-th arrival.
func at(n int64) time.Time { return time.Unix(1764547300+n, 0) }

func post(path string, body []byte) map[string]any { return request("POST", path, body) }

// ping: the {answer} arrival of a ping (B-1): `source`'s `fact` changed, for the event row `route`.
func ping(route, source, fact string) map[string]any {
	return map[string]any{"answer": map[string]any{"from": "sub", "name": "kernel/srv/sub/" + source + "/" + fact, "body": map[string]any{"route": route}}}
}

// THE PIN of the chain's facts layout (one writer, Go; one reader, the kernel): facts the Go chain
// service wrote, read by the embedded kernel with source `chain` — every version of one fact in
// order, its latest, a prefix — exactly as the service reads them back; another instance's facts by
// its handle; an unknown source refused; every source id released when the call returns. Each read
// is one call: a read row whose program (next.wasm `srcevents`) reads with the row's `frame`.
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
				"/heads":  {"source": "chain", "prefix": "chain/header/"},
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
			same := func(row any, r *chain.Record) {
				t.Helper()
				m := asMap(t, row)
				ver := make([]byte, 8)
				for i := 0; i < 8; i++ {
					ver[7-i] = byte(r.Version >> (8 * i))
				}
				rec := asMap(t, m["record"])
				if m["name"] != r.Name || !bytes.Equal(m["version"].([]byte), ver) || !asCID(t, m["cid"]).Equals(r.CID) || rec["event"] != r.Name || rec["app"] != "chain" {
					t.Fatalf("%v, want %+v", m, r)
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
			// Block 0 (chain/header/0000000000) and the three after it, read as any header is.
			heads := list("/heads")
			if len(heads) != 4 {
				t.Fatalf("%v", heads)
			}
			for i, h := range heads {
				r, err := svc.Latest(chain.HeaderName(uint32(i)))
				if err != nil {
					t.Fatal(err)
				}
				same(h, r)
			}
			// Another instance by its handle: b's facts (none under this name), read as a source.
			if got := list("/b"); len(got) != 0 {
				t.Fatalf("%v", got)
			}
			if m := seen("/nobody"); m["error"] == nil {
				t.Fatalf("an unknown source: %v", m)
			}
		})
	})
}

// The fixture app txstatus (kernel-zig/test/call/txstatus) through the embedded kernel: a submit's
// call runs kernel.beef (the chain's one host function, chain.check: the chain module run by the
// host); the half it kept rides its write (Entered.Half). A second spend of an output, its call made
// before another instance's spend of it was written, loses the chain's condition at its write
// (store.ErrRefused): nothing written, its transaction included; the call made again (one rerun, the
// same arrival bytes) refuses with the module's ERR_SPENT. Two calls made at one tip reading
// different facts both write (design 2b-2). Following: the admitting step stated the follow fact
// kernel/chain/tx/<txid>; the chain's status of it (chain.Service.StatusBody, as the chain status
// service hands it) at the version the half wrote is 409 ERR_NOT_NEWER; a transaction the instance
// does not follow is 403 ERR_NOT_SUBSCRIBED; after a proof the status `mined`, its proof checked by
// the kernel, is taken (the follow fact's next version), the handler's `on` records it, and the same
// answer again is its thread.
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
			job := func(k *Kernel, w store.Store, p viewPass) (Entered, int) {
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
			// a's call on the other instance (its own kernel, k2); b's call on ts: its half read the
			// output unspent. a is written first: b's write loses the chain's condition (refused).
			k2 := newKernel(t, e)
			ra := view(k2, "other", post("/txstatus/submit", ba), 2)
			rb := view(k, "ts", post("/txstatus/submit", bb), 1)
			tip := tipOf("ts")
			if wa, n := job(k2, other, ra); n != 0 || wa.Half == nil {
				t.Fatalf("a's write: %d reruns, half %+v", n, wa.Half)
			}
			// b's job: its write refused; the call again on the writer (one rerun, the same arrival
			// bytes and time) is the chain's refusal naming a; nothing written.
			again, reruns := job(k, ts, rb)
			if reruns != 1 || again.Step != nil {
				t.Fatalf("%+v %d", again, reruns)
			}
			if ref := refusalOf(again.Response); ref["code"] != "ERR_SPENT" || !strings.Contains(ref["reason"].(string), a.TxID().String()) {
				t.Fatalf("%v", ref)
			}
			v := mustView(t, se, "ts")
			if p := lastStepKey(v); !bytes.Equal(p, tip) {
				t.Fatal("the lost write wrote a step")
			}
			if has, _ := v.Has(chain.TxCID(*b.TxID()).Bytes()); has {
				t.Fatal("the lost write's transaction was written")
			}
			v.Close()
			// The half a's write carried wrote a's status fact.
			writesA := false
			for _, kv := range ra.Entered.Half.Puts {
				writesA = writesA || bytes.HasPrefix(kv.Key, store.FactPrefix(chain.TxName(*a.TxID()), true))
			}
			if !writesA {
				t.Fatalf("a's half: %+v", ra.Half)
			}
			if st, err := svc.Status(ctx, *b.TxID()); err != nil || st != nil {
				t.Fatalf("the chain holds the loser: %+v %v", st, err)
			}
			// Two calls made at one tip, reading different facts (two transactions): both written,
			// neither refused (design 2b-2: a write between a call and its write is no condition).
			rd, rx := view(k, "ts", post("/txstatus/submit", bd), 4), view(k, "ts", post("/txstatus/submit", bx), 5)
			if _, n := job(k, ts, rd); n != 0 {
				t.Fatalf("d: %d reruns", n)
			}
			tip = tipOf("ts")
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
			// deliver: the chain's status of txid as it holds it now, entered on the writer (as the
			// chain status service does, in a job) and written. → the call's answer when it built no
			// step (a refusal, or the thread followed), else written and its due threads run: nil.
			deliver := func(txid chainhash.Hash, n int64) *Entered {
				t.Helper()
				body, err := svc.StatusBody(ctx, txid, nil)
				if err != nil || body == nil {
					t.Fatalf("status body: %v %v", body, err)
				}
				arrival := map[string]any{"answer": map[string]any{"from": "chain", "name": store.ChainTxPrefix + txid.String(), "body": body}}
				r := enter(t, k, ts, arrival, at(n), peers)
				if r.Step == nil {
					return &r
				}
				runDue(t, k, ts, peers, 0)
				return nil
			}
			refused := func(r *Entered) string {
				if r == nil {
					return ""
				}
				c, _ := refusalOf(r.Response)["code"].(string)
				return c
			}
			if got := read(7); got["submitted"] != true || got["status"] != "pending" || got["heard"] != nil {
				t.Fatalf("%v", got)
			}
			// The status at the version the half wrote: the follow fact holds it already.
			if code := refused(deliver(*d.TxID(), 8)); code != "ERR_NOT_NEWER" {
				t.Fatalf("%q", code)
			}
			// a is held by the chain (the other instance's), not followed here.
			if code := refused(deliver(*a.TxID(), 9)); code != "ERR_NOT_SUBSCRIBED" {
				t.Fatalf("%q", code)
			}
			// Mined: the header, then the proof; the status delivered is taken, the handler records it.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(d)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *d.TxID(), d.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			if ans := deliver(*d.TxID(), 10); ans != nil {
				t.Fatalf("%+v %v", ans, refusalOf(ans.Response))
			}
			if got := read(11); got["status"] != "mined" || got["heard"] != "mined" {
				t.Fatalf("%v", got)
			}
			// The same answer again: its thread, nothing written.
			if ans := deliver(*d.TxID(), 12); ans == nil || ans.Response != nil || !ans.Thread.Defined() {
				t.Fatalf("%+v", ans)
			}
		})
	})
}
