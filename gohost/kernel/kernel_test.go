package kernel

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// The import table is the kernel's import list; a module whose imports differ is refused, named.
func TestImportTable(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			rt := b.New()
			defer rt.Close()
			m, err := rt.Compile(kernelwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			got := m.FuncImports()
			m.Close()
			if len(got) != 28 {
				t.Fatalf("%d imports", len(got))
			}
			if err := sameImports(got, imports()); err != nil {
				t.Fatal(err)
			}
			changed := append([]engine.FuncImport(nil), got...)
			for i, f := range changed {
				if f.Name == "pointer_set" {
					changed[i].Params = f.Params[:5] // the kernel before WP-K2
				}
			}
			err = sameImports(changed, imports())
			if err == nil || !strings.Contains(err.Error(), "skein_store.pointer_set(i32, i32, i32, i32, i32) -> (i32); this host defines skein_store.pointer_set(i32, i32, i32, i32, i32, i32, i32) -> (i32)") {
				t.Fatalf("%v", err)
			}
			if _, err := NewEngine(b.New(), enginetest.EmptyModule()); err == nil || !strings.Contains(err.Error(), "env.x() -> (); this host defines no such import") {
				t.Fatalf("a module with other imports: %v", err)
			}
		})
	}
}

// A minimal genesis: appended, started, state, routes, a refused check (kernel.test.js test 1), over
// the real store.
func TestGenesis(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w, _ := se.Writer("a")
			if err := k.Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			entry := genesis(t, k, "a", []any{row}, nil)
			st := asMap(t, ok(t)(k.State()))
			if !asCID(t, st["log"]).Equals(entry) || st["cursor"] != int64(1) {
				t.Fatalf("state %v", st)
			}
			routes := asMap(t, ok(t)(k.Routes()))
			if rows := routes["rows"].([]any); len(rows) != 1 || asMap(t, rows[0])["path"] != "/kernel/head" {
				t.Fatalf("routes %v", routes)
			}
			c := asMap(t, ok(t)(k.Check(map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "GET", "path": "/nothing", "query": "", "headers": map[string]any{}, "body": []byte{}}}, "time": []any{2, 0}})))
			ref := asMap(t, c["refused"])
			if ref["status"] != int64(404) || ref["code"] != "ERR_NOT_FOUND" {
				t.Fatalf("check %v", c)
			}
			r, err := k.Op("nonsense", nil)
			if err != nil || r.Error != "unknown op" {
				t.Fatalf("%+v %v", r, err)
			}
			if err := k.Close(); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// One kernel: opened on an instance, viewed, closed, reopened on ANOTHER instance; a view refuses
// every write; one open at a time; close twice.
func TestOpenViewCloseReopen(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			tips := map[string]cid.Cid{}
			for _, h := range []string{"a", "b"} {
				w, _ := se.Writer(h)
				if err := k.Open(w, quiet); err != nil {
					t.Fatal(err)
				}
				tips[h] = genesis(t, k, h, []any{row}, nil)
				if err := k.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if tips["a"].Equals(tips["b"]) {
				t.Fatal("two instances, one tip")
			}
			wa, _ := se.Writer("a")
			if err := k.Open(wa, quiet); err != nil {
				t.Fatal(err)
			}
			var ref *Refusal
			wb, _ := se.Writer("b")
			if err := k.Open(wb, quiet); !errors.As(err, &ref) || ref.Text != "already open" {
				t.Fatalf("second open: %v", err)
			}
			if !asCID(t, ok(t)(k.Tip())).Equals(tips["a"]) {
				t.Fatal("a's tip")
			}
			k.Close()
			va, _ := se.View("a")
			if err := k.OpenView(va, quiet); err != nil {
				t.Fatal(err)
			}
			if !asCID(t, ok(t)(k.Tip())).Equals(tips["a"]) {
				t.Fatal("a's tip on the view")
			}
			for _, op := range []string{"commit", "start", "drain", "append", "put", "putblock", "rebuild"} {
				r, err := k.Op(op, map[string]any{})
				if err != nil || r.Error != "a view writes nothing" {
					t.Fatalf("%s on a view: %+v %v", op, r, err)
				}
			}
			if err := k.PutBlock(rawCID([]byte("x")).Bytes(), []byte("x")); !errors.As(err, &ref) || ref.Text != "a view writes nothing" {
				t.Fatalf("put_block on a view: %v", err)
			}
			if err := k.Close(); err != nil {
				t.Fatal(err)
			}
			va.Close()                        // after the kernel reading it
			if err := k.Close(); err != nil { // nothing open: still 0
				t.Fatal(err)
			}
			r, err := k.Tip()
			if err != nil || r.Error != "no store open" {
				t.Fatalf("%+v %v", r, err)
			}
			// Reopened on the OTHER instance.
			if err := k.Open(wb, quiet); err != nil {
				t.Fatal(err)
			}
			if !asCID(t, ok(t)(k.Tip())).Equals(tips["b"]) {
				t.Fatal("b's tip")
			}
			k.Close()
			if k.Dead() != nil {
				t.Fatal(k.Dead())
			}
		})
	})
}

// WP-K2: `log` set behind the writer → the write fails: the frame `failed` ERR_NOT_APPENDED, nothing
// written (format 14: the genesis entry and its processing are one write); the kernel answers it to
// start, drain and append until closed.
func TestPointerMoved(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w, _ := se.Writer("a")
			if err := k.Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			g := asCID(t, ok(t)(k.Op("put", map[string]any{"kind": "genesis", "identity": identity, "handle": "a", "domain": "example.com", "routes": []any{row}})))
			other, _ := se.Writer("a")
			other.Begin()
			other.SetPointer("log", g.Bytes(), nil)
			if err := other.Commit(); err != nil {
				t.Fatal(err)
			}
			app := map[string]any{"kind": "log", "prev": nil, "n": 0, "time": []any{1, 0}, "genesis": g}
			r, err := k.Op("append", app)
			if err != nil || r.Error != "PointerMoved" || r.Failed == nil || r.Failed.Code != FailedNotAppended {
				t.Fatalf("%+v %v", r, err)
			}
			for _, f := range []func() (Reply, error){k.Start, k.Drain, func() (Reply, error) { return k.Op("append", app) }} {
				r, err := f()
				if err != nil || r.Failed == nil || r.Failed.Code != FailedNotAppended {
					t.Fatalf("%+v %v", r, err)
				}
			}
			if ks, _ := other.Keys(nil, nil, 0, false); len(ks) != 0 {
				t.Fatalf("%d keys written", len(ks))
			}
			p, _, _ := other.Pointer("log")
			if !bytes.Equal(p, g.Bytes()) {
				t.Fatal("the pointer moved")
			}
			k.Close()
			if k.Dead() != nil {
				t.Fatal(k.Dead())
			}
		})
	})
}

// skein_boot of the committed test images, through the engine: the node image (default + ../chain):
// first the entry it needs (nothing written), then made; opened. The A5 overlay (WP-K5: own_chain
// false). A refusal writes nothing.
func TestBoot(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			src, _ := se.Writer("boot/1")
			dst, _ := se.Writer("chain")
			img := image(t, src, `{"install": ["../chain"]}`)
			ans, err := k.Boot(src, dst, bootArgs(img, map[string]any{}, "chain"), quiet)
			if err != nil {
				t.Fatal(err)
			}
			need, _ := dagcbor.Map(ans)
			if l, _ := need["need"].([]any); len(l) != 1 || l[0] != "../chain" {
				t.Fatalf("%v", need)
			}
			if _, has, _ := dst.Pointer("log"); has {
				t.Fatal("a need wrote a pointer")
			}
			chain := walk(t, src, root+"/kernel-zig/test/boot/chain")
			ans, err = k.Boot(src, dst, bootArgs(img, map[string]any{"../chain": chain}, "chain"), quiet)
			if err != nil {
				t.Fatal(err)
			}
			made, _ := dagcbor.Map(ans)
			if made["own_chain"] != true || len(made["apps"].([]any)) != 1 {
				t.Fatalf("%v", made)
			}
			// Nothing open after: a writer opens; entry 0 processed.
			if err := k.Open(dst, quiet); err != nil {
				t.Fatal(err)
			}
			ok(t)(k.Start())
			if !asCID(t, ok(t)(k.Tip())).Equals(asCID(t, made["entry"])) {
				t.Fatal("tip")
			}
			if !asCID(t, ok(t)(k.Head("main"))).Equals(asCID(t, made["tree"])) {
				t.Fatal("head main")
			}
			if rows := asMap(t, ok(t)(k.Routes()))["rows"].([]any); len(rows) != 8 {
				t.Fatalf("%d rows", len(rows))
			}
			st := asMap(t, ok(t)(k.State()))
			if st["cursor"] != int64(1) {
				t.Fatalf("%v", st)
			}
			k.Close()

			// The A5 overlay: its own handle, no chain app.
			ov, _ := se.Writer("ov")
			img2 := image(t, src, `{"install": ["../overlay-a5"]}`)
			a5 := walk(t, src, root+"/kernel-zig/test/boot/overlay-a5")
			ans, err = k.Boot(src, ov, bootArgs(img2, map[string]any{"../overlay-a5": a5}, "ov"), quiet)
			if err != nil {
				t.Fatal(err)
			}
			made2, _ := dagcbor.Map(ans)
			if made2["own_chain"] != false {
				t.Fatalf("%v", made2)
			}
			// Into an instance: refused, nothing changed.
			var ref *Refusal
			if _, err := k.Boot(src, ov, bootArgs(img2, map[string]any{"../overlay-a5": a5}, "ov"), quiet); !errors.As(err, &ref) || ref.Text != "dst not empty: it has a log" {
				t.Fatalf("%v", err)
			}
			// A refused image (no etc/routes.json) leaves no pointer.
			bad, _ := se.Writer("bad")
			_, err = k.Boot(src, bad, bootArgs([]any{map[string]any{"path": "x", "mode": "100644", "blob": gitBlob(t, src, []byte("x"))}}, map[string]any{}, "bad"), quiet)
			if !errors.As(err, &ref) || !strings.Contains(ref.Text, "etc/routes.json") {
				t.Fatalf("%v", err)
			}
			if _, has, _ := bad.Pointer("log"); has {
				t.Fatal("a refusal wrote a pointer")
			}
			if _, err := k.Boot(src, bad, []byte{0xff}, quiet); !errors.As(err, &ref) || ref.Text != "args malformed: not dag-cbor" {
				t.Fatalf("%v", err)
			}
		})
	})
}

// A program call (next.wasm `pass`) and every trap class through the kernel, on each backend; the
// fuel of the same call is the same number on every backend.
func TestProgramsAndTraps(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	fuels := map[string]any{}
	es, names := allEngines(t)
	for i, e := range es {
		t.Run(names[i], func(t *testing.T) {
			k := newKernel(t, e)
			s := mem.New("chain")
			w, _ := s.Writer("a")
			if err := k.Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			genesis(t, k, "a", []any{row}, nil)
			p := putProgram(t, k, "next", next, nil)
			r := asMap(t, ok(t)(k.CallProgram(map[string]any{"program": p, "fn": "pass", "arg": []byte{}, "now": 1})))
			if r["ok"] != true {
				t.Fatalf("%v", r)
			}
			fuels[names[i]] = r["fuel"]
			for _, c := range enginetest.TrapCases {
				t.Run(c.Name, func(t *testing.T) {
					tp := putProgram(t, k, "trap", c.Module(), nil)
					r := asMap(t, ok(t)(k.CallProgram(map[string]any{"program": tp, "fn": "f", "arg": []byte{}, "now": 1})))
					if r["ok"] != false || r["error"] != c.Text {
						t.Fatalf("%v, want %q", r, c.Text)
					}
				})
			}
			ep := putProgram(t, k, "empty", enginetest.EmptyModule(), nil)
			if r := asMap(t, ok(t)(k.CallProgram(map[string]any{"program": ep, "fn": "f", "arg": []byte{}, "now": 1}))); r["ok"] != true {
				t.Fatalf("%v", r)
			}
			k.Close()
			if k.Dead() != nil || len(k.guests) != 0 {
				t.Fatalf("dead %v, %d program instances left", k.Dead(), len(k.guests))
			}
		})
	}
	var first any
	for n, f := range fuels {
		if first == nil {
			first = f
		} else if f != first {
			t.Fatalf("fuel differs: %v (%s)", fuels, n)
		}
	}
}

// Program instances are closed after each run; a program is compiled once per Engine for every
// kernel; one compiled kernel, instantiated twice, two independent instances.
func TestProgramInstancesClosed(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		s := mem.New("chain")
		var ks [2]*Kernel
		var progs [2]cid.Cid
		for i := range ks {
			ks[i] = newKernel(t, e)
			w, _ := s.Writer([]string{"a", "b"}[i])
			if err := ks[i].Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			genesis(t, ks[i], []string{"a", "b"}[i], []any{row}, nil)
			progs[i] = putProgram(t, ks[i], "next", next, nil)
		}
		compiled := e.compiled.Load()
		for n := 0; n < 200; n++ {
			for i, k := range ks {
				r := asMap(t, ok(t)(k.CallProgram(map[string]any{"program": progs[i], "fn": "pass", "arg": []byte{}, "now": 1})))
				if r["ok"] != true {
					t.Fatalf("%v", r)
				}
			}
		}
		if e.live.Load() != 0 || len(ks[0].guests)+len(ks[1].guests) != 0 {
			t.Fatalf("%d program instances alive", e.live.Load())
		}
		if got := e.compiled.Load() - compiled; got > 1 {
			t.Fatalf("next.wasm compiled %d more times", got)
		}
		if asCID(t, ok(t)(ks[0].Tip())).Equals(asCID(t, ok(t)(ks[1].Tip()))) {
			t.Fatal("two kernels, one state")
		}
		for _, k := range ks {
			k.Close()
		}
	})
}

// failingStore: Get fails (an I/O error, not "absent").
type failingStore struct{ store.Store }

func (f failingStore) Get([]byte) ([]byte, bool, error) {
	return nil, false, errors.New("disk on fire")
}

// A store error on an import with no error answer fails the call and kills the Kernel; a new Kernel
// works.
func TestStoreFaultKillsTheKernel(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		s := mem.New("chain")
		k := newKernel(t, e)
		w, _ := s.Writer("a")
		if err := k.Open(w, quiet); err != nil {
			t.Fatal(err)
		}
		genesis(t, k, "a", []any{row}, nil)
		k.Close()
		w2, _ := s.Writer("a")
		err := k.Open(failingStore{w2}, quiet)
		if !errors.Is(err, ErrDead) || !strings.Contains(err.Error(), "skein_store.get: disk on fire") {
			t.Fatalf("%v", err)
		}
		if k.Dead() == nil {
			t.Fatal("not dead")
		}
		if _, err := k.Tip(); !errors.Is(err, ErrDead) {
			t.Fatalf("%v", err)
		}
		k.Discard()
		if !errors.Is(k.Dead(), ErrDiscarded) {
			t.Fatal(k.Dead())
		}
		k2 := newKernel(t, e)
		w3, _ := s.Writer("a")
		if err := k2.Open(w3, quiet); err != nil {
			t.Fatal(err)
		}
		ok(t)(k2.Tip())
		k2.Close()
	})
}

// The peer requests: the wallet's dag-cbor byte string unwrapped and the answer wrapped; the chain
// map handed through; the error texts.
func TestPeerRequests(t *testing.T) {
	k := &Kernel{}
	if _, err := k.request("wallet", dagcbor.MustEncode([]byte{1})); err == nil || err.Error() != "this host answers no wallet" {
		t.Fatal(err)
	}
	var seen []byte
	k.peers.Wallet = func(f []byte) ([]byte, error) { seen = f; return []byte{9, 9}, nil }
	ans, err := k.request("wallet", dagcbor.MustEncode([]byte{1, 2, 3}))
	if err != nil || !bytes.Equal(seen, []byte{1, 2, 3}) || !bytes.Equal(ans, dagcbor.MustEncode([]byte{9, 9})) {
		t.Fatalf("%x %x %v", seen, ans, err)
	}
	if _, err := k.request("wallet", dagcbor.MustEncode("text")); err == nil || err.Error() != "wallet: the request is not a byte string" {
		t.Fatal(err)
	}
	if _, err := k.request("chain", nil); err == nil || err.Error() != "this host answers no chain" {
		t.Fatal(err)
	}
	if _, err := k.request("other", nil); err == nil || err.Error() != "this host answers no other" {
		t.Fatal(err)
	}
}

// WP-K4 through the engine: a service event commits into its row; `delivered` names its place on a
// view; a redelivery is 409; an unflagged one 403; `events` answers (kernel.test.js's K4 test).
func TestServiceEventDeliveredEvents(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w, _ := se.Writer("glue")
			if err := k.Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			svc := map[string]any{"kind": "event", "name": "x/svc", "service": "chain", "handler": "x.h"}
			genesis(t, k, "glue", []any{row, svc}, nil)
			if r, err := k.Delivered("x/svc"); err != nil || string(r.OK) != "\xf6" {
				t.Fatalf("%+v %v", r, err)
			}
			thread := cborCID(map[string]any{"kind": "thread", "of": "the node"})
			tx := []byte("a transaction")
			block := rawCID(tx)
			arrival := func(s, i int, flagged bool) map[string]any {
				a := map[string]any{"event": map[string]any{"kind": "event", "app": "chain", "event": "chain/watch/glue/x/svc", "v": s}, "name": "x/svc", "time": []any{2, s}}
				if flagged {
					a["service"] = "chain"
					a["place"] = map[string]any{"s": s, "i": i, "thread": thread}
					a["blocks"] = []any{map[string]any{"cid": block, "bytes": tx}}
				}
				return a
			}
			r, err := k.Check(arrival(5, 0, true))
			if err != nil {
				t.Fatal(err)
			}
			fs, err := dagcbor.Fields(r.OK)
			if err != nil || fs["ready"] == nil {
				t.Fatalf("%v %v", fs, err)
			}
			c := asMap(t, ok(t)(k.Commit(fs["ready"])))
			if c["committed"] == nil {
				t.Fatalf("%v", c)
			}
			if b, has, err := k.GetBlock(block.Bytes()); err != nil || !has || !bytes.Equal(b, tx) {
				t.Fatal("the carried block")
			}
			un := asMap(t, ok(t)(k.Check(arrival(6, 0, false))))
			if asMap(t, un["refused"])["code"] != "ERR_SERVICE" {
				t.Fatalf("%v", un)
			}
			k.Close()
			v, _ := se.View("glue")
			defer v.Close()
			if err := k.OpenView(v, quiet); err != nil {
				t.Fatal(err)
			}
			d := asMap(t, ok(t)(k.Delivered("x/svc")))
			if d["s"] != int64(5) || d["i"] != int64(0) || !asCID(t, d["thread"]).Equals(thread) {
				t.Fatalf("%v", d)
			}
			again := asMap(t, ok(t)(k.Check(arrival(5, 0, true))))
			if asMap(t, again["refused"])["code"] != "ERR_DELIVERED" {
				t.Fatalf("%v", again)
			}
			if ev := ok(t)(k.Events(map[string]any{"prefix": ""})).([]any); len(ev) != 0 {
				t.Fatalf("%v", ev)
			}
			if r, err := k.Events(map[string]any{"limit": 1}); err != nil || !strings.HasPrefix(r.Error, "events: want") {
				t.Fatalf("%+v %v", r, err)
			}
			k.Close()
		})
	})
}

// WP-K5 through the engine: a handler-less row's chain.beef asks Peers.Chain; CHECK hands off with
// the pass as given; no chain service: refused 500 with the host's text; the `chain` import on a view.
func TestChainService(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		s := mem.New("chain")
		k := newKernel(t, e)
		w, _ := s.Writer("glue")
		if err := k.Open(w, quiet); err != nil {
			t.Fatal(err)
		}
		mod := rawCID(next)
		if err := k.PutBlock(mod.Bytes(), next); err != nil {
			t.Fatal(err)
		}
		prog := asCID(t, ok(t)(k.Op("put", map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": mod}, "inputs": map[string]any{}, "services": []any{}, "description": "the skein-next test program"})))
		app := asCID(t, ok(t)(k.Op("put", map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})))
		svc := map[string]any{"kind": "event", "name": "next/svc", "service": "chain", "handler": "next.main.event"}
		submit := map[string]any{"kind": "request", "path": "/submit", "role": "anyone", "checks": []any{"chain.beef"}, "callback": "next/svc", "answer": "/read"}
		state := map[string]any{"kind": "request", "path": "/state", "role": "anyone", "checks": []any{"next.main.chainevents"}, "handler": "next.main.handle"}
		genesis(t, k, "glue", []any{row, svc, submit, state}, map[string]any{"heads": map[string]any{"next/app": app}, "services": map[string]any{"next": []any{"chain"}}})
		tip := asCID(t, ok(t)(k.Tip()))
		req := func(path string, body []byte) map[string]any {
			return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}}, "time": []any{3, 0}}
		}
		beef := []byte("a beef")
		none := asMap(t, asMap(t, ok(t)(k.Check(req("/submit", beef))))["refused"])
		if none["status"] != int64(500) || none["reason"] != "check chain.beef: the chain service failed: this host answers no chain" {
			t.Fatalf("%v", none)
		}
		k.Close()

		var asked []map[string]any
		ticket := bytes.Repeat([]byte{5}, 16)
		peers := Peers{Notify: quiet.Notify, Chain: func(v []byte) ([]byte, error) {
			m, err := dagcbor.Map(v)
			if err != nil {
				return nil, err
			}
			asked = append(asked, m)
			if m["op"] == "events" {
				return dagcbor.Encode(map[string]any{"rows": []any{map[string]any{"name": "chain/tip"}}})
			}
			return dagcbor.Encode(map[string]any{"pass": map[string]any{"ticket": ticket}})
		}}
		w2, _ := s.Writer("glue")
		if err := k.Open(w2, peers); err != nil {
			t.Fatal(err)
		}
		h := asMap(t, asMap(t, ok(t)(k.Check(req("/submit", beef))))["handoff"])
		chain := h["chain"].([]any)
		if len(chain) != 1 || !bytes.Equal(asMap(t, chain[0])["ticket"].([]byte), ticket) || asMap(t, h["row"])["callback"] != "next/svc" {
			t.Fatalf("%v", h)
		}
		if len(asked) != 1 || asked[0]["op"] != "register" || !bytes.Equal(asked[0]["body"].([]byte), beef) || asked[0]["callback"] != "next/svc" {
			t.Fatalf("%v", asked)
		}
		if !asCID(t, ok(t)(k.Tip())).Equals(tip) {
			t.Fatal("a hand-off wrote")
		}
		k.Close()
		v, _ := s.View("glue")
		defer v.Close()
		if err := k.OpenView(v, peers); err != nil {
			t.Fatal(err)
		}
		// On a view: the same hand-off, and the `chain` import {op: "events"} (overlay-facts step 1):
		// the peer's rows.
		if _, isMap := asMap(t, ok(t)(k.Check(req("/submit", beef))))["handoff"].(map[string]any); !isMap {
			t.Fatal("no hand-off on a view")
		}
		seen := asMap(t, asMap(t, ok(t)(k.Check(req("/state", []byte{}))))["refused"])
		if seen["status"] != int64(418) || seen["reason"] != "rows 1 chain/tip" {
			t.Fatalf("%v", seen)
		}
		if len(asked) != 3 || asked[1]["op"] != "register" || asked[2]["op"] != "events" || asked[2]["name"] != "chain/tip" || asked[2]["latest"] != true {
			t.Fatalf("%v", asked)
		}
		k.Close()
	})
}

// N kernels on N goroutines, each its own instance; -race clean.
func TestConcurrentKernels(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		s := mem.New("chain")
		const n = 8
		ks := make([]*Kernel, n)
		ps := make([]cid.Cid, n)
		for g := range ks {
			ks[g] = newKernel(t, e)
			h := string(rune('a' + g))
			w, _ := s.Writer(h)
			if err := ks[g].Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			genesis(t, ks[g], h, []any{row}, nil)
			ps[g] = putProgram(t, ks[g], "next", next, nil)
			ks[g].Close()
		}
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for g := range ks {
			wg.Add(1)
			go func(k *Kernel, h string, p cid.Cid) {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					w, _ := s.Writer(h)
					if err := k.Open(w, quiet); err != nil {
						errs <- err
						return
					}
					r, err := k.CallProgram(map[string]any{"program": p, "fn": "pass", "arg": []byte{}, "now": 1})
					if err != nil || r.Error != "" {
						errs <- errors.Join(err, errors.New(r.Error))
						return
					}
					if err := k.Close(); err != nil {
						errs <- err
						return
					}
				}
			}(ks[g], string(rune('a'+g)), ps[g])
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})
}
