package kernel

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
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

// joinWriter: a writer that takes chain_part and commits it with its batch (the pool's join,
// pool/join.go, in its smallest form); parts: every part it was given; before: called after the part
// is added and before the batch's commit (a race made in the test).
type joinWriter struct {
	store.Store
	svc    *chain.Service
	part   []byte
	parts  [][]byte
	before func()
}

// Hold: the writer's own conditions (what the write read), as the pool's join holds them.
func (j *joinWriter) Step(st store.Step) error { return j.Store.(store.Conditional).Step(st) }

func (j *joinWriter) Hold(rs ...store.Range) error { return j.Store.(store.Conditional).Hold(rs...) }

// Chain: a chain part added to the open batch.
func (j *joinWriter) Chain(p store.ChainPart) error { return j.Store.(store.Conditional).Chain(p) }

func (j *joinWriter) ChainPart(b []byte) error {
	j.part = append([]byte(nil), b...)
	j.parts = append(j.parts, j.part)
	return nil
}

func (j *joinWriter) Commit() error {
	part := j.part
	j.part = nil
	if part == nil {
		return j.Store.Commit()
	}
	cp, err := j.svc.Part(part)
	if err != nil {
		j.Store.Rollback()
		return err
	}
	j.Store.(store.Conditional).Chain(cp)
	if j.before != nil {
		j.before()
	}
	return j.Store.Commit()
}

// chainOn: a chain service on se (regtest), its module the embedded kernel's skein_chain on a kernel
// of its own with nothing open (as the pool's Chain), started (block 0 written).
func chainOn(t *testing.T, e *Engine, se store.Engine) *chain.Service {
	t.Helper()
	svc, err := chain.New(chain.Config{Store: se, Network: chain.Regtest})
	if err != nil {
		t.Fatal(err)
	}
	mk := newKernel(t, e)
	mod := func(_ context.Context, frame []byte) ([]byte, error) {
		return mk.Chain(frame, Peers{Chain: svc.Read, Source: sourcesOf(se)})
	}
	if err := svc.Start(context.Background(), mod); err != nil {
		t.Fatal(err)
	}
	return svc
}

// bootTxstatus: instance h from the default image with the fixture app txstatus.
func bootTxstatus(t *testing.T, k *Kernel, se store.Engine, h string) {
	t.Helper()
	src, _ := se.Writer("boot/" + h)
	dst, _ := se.Writer(h)
	img := image(t, src, `{"install": ["../txstatus"]}`)
	app := walk(t, src, root+"/kernel-zig/test/call/txstatus")
	if _, err := k.Boot(src, dst, bootArgs(img, map[string]any{"../txstatus": app}, h), quiet); err != nil {
		t.Fatal(err)
	}
	if err := k.Open(dst, quiet); err != nil {
		t.Fatal(err)
	}
	runDue(t, k, 0)
	k.Close()
}

func post(path string, body []byte, n int64) map[string]any {
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}}, "time": []any{1764547300 + n, 0}}
}

func get(path string, n int64) map[string]any {
	a := post(path, nil, n)
	asMapAny(a["request"])["payload"].(map[string]any)["method"] = "GET"
	return a
}

func asMapAny(v any) map[string]any { m, _ := v.(map[string]any); return m }

func ping(route, source, fact string, n int64) map[string]any {
	return map[string]any{"name": route, "event": map[string]any{"source": source, "fact": fact}, "time": []any{1764547300 + n, 0}}
}

// THE PIN of the chain's facts layout (one writer, Go; one reader, the kernel): facts the Go chain
// service wrote, read by the embedded kernel through `events` with source `chain` — every version of
// one fact in order, its latest, a prefix — exactly as the service reads them back; another instance's
// facts by its handle; an unknown source refused; every source id released when the op returns.
func TestTheOneRead(t *testing.T) {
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
			k := newKernel(t, e)
			for _, h := range []string{"a", "b"} {
				w, _ := se.Writer(h)
				if err := k.Open(w, quiet); err != nil {
					t.Fatal(err)
				}
				genesis(t, k, h, []any{row}, nil)
				k.Close()
			}
			v, _ := se.View("a")
			defer v.Close()
			if err := k.OpenView(v, Peers{Notify: quiet.Notify, Source: sourcesOf(se)}); err != nil {
				t.Fatal(err)
			}
			rows := func(q map[string]any) []any {
				t.Helper()
				return ok(t)(k.Events(q)).([]any)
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
			all := rows(map[string]any{"source": "chain", "name": chain.TipName})
			if len(all) != 4 {
				t.Fatalf("%v", all)
			}
			for i := range all {
				same(all[i], want[i])
			}
			latest := rows(map[string]any{"source": "chain", "name": chain.TipName, "latest": true})
			if len(latest) != 1 {
				t.Fatalf("%v", latest)
			}
			same(latest[0], want[3])
			after := rows(map[string]any{"source": "chain", "name": chain.TipName, "after": asMap(t, all[0])["version"]})
			if len(after) != 3 {
				t.Fatalf("after: %v", after)
			}
			// Block 0 (chain/header/0000000000) and the three after it, read as any header is.
			heads := rows(map[string]any{"source": "chain", "prefix": "chain/header/"})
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
			if got := rows(map[string]any{"source": "b", "prefix": "x/"}); len(got) != 0 {
				t.Fatalf("%v", got)
			}
			if r, err := k.Events(map[string]any{"source": "nobody", "name": "x"}); err != nil || r.Error == "" {
				t.Fatalf("an unknown source: %+v %v", r, err)
			}
			if len(k.sources) != 0 {
				t.Fatalf("%d sources kept past the op", len(k.sources))
			}
			k.Close()
		})
	})
}

// againOf: the kind of a COMMIT's `again` answer ("" none).
func againOf(t *testing.T, v any) string {
	t.Helper()
	m := asMap(t, v)
	if m["again"] == nil {
		return ""
	}
	k, _ := asMap(t, m["again"])["kind"].(string)
	return k
}

// The fixture app txstatus (kernel-zig/test/call/txstatus) through the embedded kernel: a submit's
// CHECK runs chain.beef (the chain module in the kernel over the host's reads); its COMMIT records it
// with the module and hands the part to the store (chain_part), written with the entry. A second
// spend of an output, recorded before another instance's spend of it was written, loses the chain's
// condition at its write (-3 → {again: {kind: "store"}}): nothing written, its transaction included,
// the kernel still the writer; the CHECK again refuses with the module's ERR_SPENT. Two READYs checked at one tip reading different
// facts both commit (design 2b-2). The ping: the subscription the
// handler stated admits it, the kernel reads the chain's fact and the route records it; the same
// version again is 409 ERR_NOT_NEWER; a fact not subscribed to is 403 ERR_NOT_SUBSCRIBED; after a
// proof the next ping records `mined`.
func TestSubmitAndPing(t *testing.T) {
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
			peers := Peers{Notify: quiet.Notify, Source: sourcesOf(se), Chain: svc.Read}
			open := func(h string) *joinWriter {
				w, _ := se.Writer(h)
				j := &joinWriter{Store: w, svc: svc}
				if err := k.Open(j, peers); err != nil {
					t.Fatal(err)
				}
				return j
			}
			check2 := func(k *Kernel, arrival any) dagcbor.Raw {
				t.Helper()
				r, err := k.Check(arrival)
				if err != nil {
					t.Fatal(err)
				}
				fs, _ := dagcbor.Fields(r.OK)
				if fs["ready"] == nil {
					t.Fatalf("not ready: %v %q", asMap(t, ok(t)(r, nil)), r.Error)
				}
				return fs["ready"]
			}
			check := func(arrival any) dagcbor.Raw {
				t.Helper()
				r, err := k.Check(arrival)
				if err != nil {
					t.Fatal(err)
				}
				fs, _ := dagcbor.Fields(r.OK)
				if fs["ready"] == nil {
					t.Fatalf("not ready: %v %q", asMap(t, ok(t)(r, nil)), r.Error)
				}
				return fs["ready"]
			}
			tipOf := func(h string) []byte {
				v, _ := se.View(h)
				defer v.Close()
				return lastStepKey(v)
			}
			// a checked on another instance (its own kernel, k2); b checked on ts. b's COMMIT records it
			// with the module (the output unspent as it reads), and before its write lands a is written
			// by the other instance: b's write loses the chain's condition (-3 → again, kind store).
			k2 := newKernel(t, e)
			wo, _ := se.Writer("other")
			jo := &joinWriter{Store: wo, svc: svc}
			if err := k2.Open(jo, peers); err != nil {
				t.Fatal(err)
			}
			ra := check2(k2, post("/txstatus/submit", ba, 2))
			j := open("ts")
			rb := check(post("/txstatus/submit", bb, 1))
			tip := tipOf("ts")
			j.before = func() {
				j.before = nil
				if ca := asMap(t, ok(t)(k2.Commit(ra))); ca["committed"] == nil || len(jo.parts) != 1 {
					t.Fatalf("%v %d", ca, len(jo.parts))
				}
			}
			if kind := againOf(t, ok(t)(k.Commit(rb))); kind != "store" {
				t.Fatalf("again %q", kind)
			}
			k2.Close()
			v, _ := se.View("ts")
			if p := lastStepKey(v); !bytes.Equal(p, tip) {
				t.Fatal("the lost commit wrote a step")
			}
			if has, _ := v.Has(chain.TxCID(*b.TxID()).Bytes()); has {
				t.Fatal("the lost commit's transaction was written")
			}
			v.Close()
			// The part a's COMMIT handed over named a's status fact.
			if got, _ := dagcbor.Map(jo.parts[0]); got == nil || !strings.Contains(fmt.Sprint(got["writes"]), chain.TxName(*a.TxID())) {
				t.Fatalf("a's part: %v", got)
			}
			if st, err := svc.Status(ctx, *b.TxID()); err != nil || st != nil {
				t.Fatalf("the chain holds the loser: %+v %v", st, err)
			}
			// The same kernel, still the writer: the CHECK again is the chain's refusal naming a.
			r, err := k.Check(post("/txstatus/submit", bb, 3))
			if err != nil {
				t.Fatal(err)
			}
			if ref := asMap(t, asMap(t, ok(t)(r, nil))["refused"]); ref["code"] != "ERR_SPENT" || !bytes.Contains([]byte(ref["reason"].(string)), []byte(a.TxID().String())) {
				t.Fatalf("%v", ref)
			}
			// Two READYs checked at one tip, reading different facts (two transactions): both written,
			// neither sent back (design 2b-2: a commit between a check and its COMMIT is no condition).
			rd, rx := check(post("/txstatus/submit", bd, 4)), check(post("/txstatus/submit", bx, 5))
			if cd := asMap(t, ok(t)(k.Commit(rd))); cd["committed"] == nil {
				t.Fatalf("%v", cd)
			}
			tip = tipOf("ts")
			if cx := asMap(t, ok(t)(k.Commit(rx))); cx["committed"] == nil || bytes.Equal(tipOf("ts"), tip) {
				t.Fatalf("%v", cx)
			}
			runDue(t, k, 0)
			k.Close()

			txd, txb := chain.TxName(*d.TxID()), chain.TxName(*b.TxID())
			read := func(n int64) map[string]any {
				t.Helper()
				r := asMap(t, asMap(t, asMap(t, ok(t)(k.Check(get("/txstatus/tx/"+d.TxID().String(), n))))["read"])["answer"])
				body, err := dagcbor.Decode(r["body"].([]byte))
				if err != nil {
					t.Fatal(err)
				}
				return asMap(t, body)
			}
			commitPing := func(fact string, n int64) map[string]any {
				t.Helper()
				r, err := k.Check(ping("txstatus/status", "chain", fact, n))
				if err != nil || r.Error != "" {
					t.Fatalf("%v %q", err, r.Error)
				}
				fs, _ := dagcbor.Fields(r.OK)
				if fs["ready"] == nil {
					return asMap(t, asMap(t, ok(t)(r, nil))["refused"])
				}
				out := asMap(t, ok(t)(k.Commit(fs["ready"])))
				if out["committed"] == nil {
					t.Fatalf("%v", out)
				}
				runDue(t, k, 0)
				return nil
			}
			open("ts")
			if ref := commitPing(txd, 7); ref != nil {
				t.Fatalf("%v", ref)
			}
			if got := read(8); got["submitted"] != true || got["status"] != "pending" {
				t.Fatalf("%v", got)
			}
			if ref := commitPing(txd, 9); ref == nil || ref["code"] != "ERR_NOT_NEWER" {
				t.Fatalf("%v", ref)
			}
			if ref := commitPing(txb, 10); ref == nil || ref["code"] != "ERR_NOT_SUBSCRIBED" {
				t.Fatalf("%v", ref)
			}
			// Mined: the header, then the proof; the next ping records it.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(d)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *d.TxID(), d.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			if ref := commitPing(txd, 11); ref != nil {
				t.Fatalf("%v", ref)
			}
			if got := read(12); got["status"] != "mined" || got["height"] != int64(c.Height()) {
				t.Fatalf("%v", got)
			}
			k.Close()
		})
	})
}
