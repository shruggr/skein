package kernel

import (
	"bytes"
	"context"
	"testing"

	chain "github.com/shruggr/skein/gohost/chainsvc"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// The chain slice through the embedded kernel (plan-chain-slice-answers.md boundary 1-4, 6-9).

// sourcesOf: Peers.Source over se as the pool gives it — the chain, or an instance with a log.
func sourcesOf(se store.Engine) func(string) (store.View, error) {
	return func(name string) (store.View, error) {
		v, err := store.Source(se, name)
		if err != nil || name == store.ChainSource {
			return v, err
		}
		if _, ok, err := v.Pointer("log"); err != nil || !ok {
			v.Close()
			return nil, err
		}
		return v, nil
	}
}

// joinWriter: a writer that takes chain_tx and joins the chain service's part at its commit (the
// pool's join, pool/join.go, in its smallest form); named: every BEEF CID it was given.
type joinWriter struct {
	store.Store
	svc   *chain.Service
	tx    []byte
	named [][]byte
}

func (j *joinWriter) ChainTx(c []byte) error {
	j.tx = append([]byte(nil), c...)
	j.named = append(j.named, j.tx)
	return nil
}

func (j *joinWriter) Commit() error {
	tx := j.tx
	j.tx = nil
	if tx == nil {
		return j.Store.Commit()
	}
	beef, _, err := j.Store.Get(tx)
	if err != nil {
		return err
	}
	part, saved, err := j.svc.Join(context.Background(), beef)
	if err != nil {
		j.Store.Rollback()
		return err
	}
	j.Store.(store.Conditional).Chain(part)
	if err := j.Store.Commit(); err != nil {
		return err
	}
	saved()
	return nil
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
	ok(t)(k.Start())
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
			svc, err := chain.New(chain.Config{Store: se, Network: chain.Regtest})
			if err != nil {
				t.Fatal(err)
			}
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
			want, err := svc.Versions(chain.TipName)
			if err != nil || len(want) != 3 {
				t.Fatalf("%d %v", len(want), err)
			}
			all := rows(map[string]any{"source": "chain", "name": chain.TipName})
			if len(all) != 3 {
				t.Fatalf("%v", all)
			}
			for i := range all {
				same(all[i], want[i])
			}
			latest := rows(map[string]any{"source": "chain", "name": chain.TipName, "latest": true})
			if len(latest) != 1 {
				t.Fatalf("%v", latest)
			}
			same(latest[0], want[2])
			after := rows(map[string]any{"source": "chain", "name": chain.TipName, "after": asMap(t, all[0])["version"]})
			if len(after) != 2 {
				t.Fatalf("after: %v", after)
			}
			heads := rows(map[string]any{"source": "chain", "prefix": "chain/header/"})
			if len(heads) != 3 {
				t.Fatalf("%v", heads)
			}
			for i, h := range heads {
				r, err := svc.Latest(chain.HeaderName(uint32(i + 1)))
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

// The fixture app txstatus (kernel-zig/test/call/txstatus) through the embedded kernel: a submit's
// CHECK asks the chain (`chain` {op: "validate"}); its COMMIT names the BEEF block to the store
// (chain_tx) and is written with the chain's part; a second spend of the same output, checked first,
// is refused by the chain at its COMMIT (-3 → 409 ERR_CHAIN_REFUSED, nothing written, its BEEF block
// included). The ping: the subscription the handler stated admits it, the kernel reads the chain's
// fact and the route records it; the same version again is 409 ERR_NOT_NEWER; a fact not subscribed
// to is 403 ERR_NOT_SUBSCRIBED; after a proof the next ping records `mined`.
func TestSubmitAndPing(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			ctx := context.Background()
			svc, err := chain.New(chain.Config{Store: se, Network: chain.Regtest})
			if err != nil {
				t.Fatal(err)
			}
			c := chaintest.New(t)
			f := c.Fund(1)
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(f)}); err != nil {
				t.Fatal(err)
			}
			a, b := c.Spend(f, 0, 900, nil), c.Spend(f, 0, 800, nil)
			ba, bb := chaintest.BEEF(t, a), chaintest.BEEF(t, b)
			k := newKernel(t, e)
			bootTxstatus(t, k, se, "ts")
			peers := Peers{Notify: quiet.Notify, Source: sourcesOf(se), Chain: func(v []byte) ([]byte, error) { return svc.Answer(ctx, v) }}
			open := func() *joinWriter {
				w, _ := se.Writer("ts")
				j := &joinWriter{Store: w, svc: svc}
				if err := k.Open(j, peers); err != nil {
					t.Fatal(err)
				}
				return j
			}
			ready := func(arrival any) dagcbor.Raw {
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
			j := open()
			ra, rb := ready(post("/txstatus/submit", ba, 1)), ready(post("/txstatus/submit", bb, 2))
			ca := asMap(t, ok(t)(k.Commit(ra)))
			if ca["committed"] == nil || len(j.named) != 1 || !bytes.Equal(j.named[0], rawCID(ba).Bytes()) {
				t.Fatalf("%v %x", ca, j.named)
			}
			tip := asCID(t, ok(t)(k.Tip()))
			cb := asMap(t, asMap(t, ok(t)(k.Commit(rb)))["refused"])
			if cb["status"] != int64(409) || cb["code"] != "ERR_CHAIN_REFUSED" {
				t.Fatalf("%v", cb)
			}
			k.Close()
			v, _ := se.View("ts")
			if p, _, _ := v.Pointer("log"); !bytes.Equal(p, tip.Bytes()) {
				t.Fatal("the refused commit moved the log")
			}
			if has, _ := v.Has(rawCID(bb).Bytes()); has {
				t.Fatal("the refused commit's BEEF block was written")
			}
			v.Close()

			txa, txb := chain.TxName(*a.TxID()), chain.TxName(*b.TxID())
			read := func(n int64) map[string]any {
				t.Helper()
				r := asMap(t, asMap(t, asMap(t, ok(t)(k.Check(get("/txstatus/tx/"+a.TxID().String(), n))))["read"])["answer"])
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
					return asMap(t, out["refused"])
				}
				return nil
			}
			open()
			if ref := commitPing(txa, 3); ref != nil {
				t.Fatalf("%v", ref)
			}
			if got := read(4); got["submitted"] != true || got["status"] != "pending" {
				t.Fatalf("%v", got)
			}
			if ref := commitPing(txa, 5); ref == nil || ref["code"] != "ERR_NOT_NEWER" {
				t.Fatalf("%v", ref)
			}
			if ref := commitPing(txb, 6); ref == nil || ref["code"] != "ERR_NOT_SUBSCRIBED" {
				t.Fatalf("%v", ref)
			}
			// Mined: the header, then the proof; the next ping records it.
			if _, err := svc.TakeHeaders(ctx, c.Height()+1, [][]byte{c.Mine(a)}); err != nil {
				t.Fatal(err)
			}
			if err := svc.OfferProof(ctx, *a.TxID(), a.MerklePath.Bytes()); err != nil {
				t.Fatal(err)
			}
			if ref := commitPing(txa, 7); ref != nil {
				t.Fatalf("%v", ref)
			}
			if got := read(8); got["status"] != "mined" || got["height"] != int64(c.Height()) {
				t.Fatalf("%v", got)
			}
			k.Close()
		})
	})
}
