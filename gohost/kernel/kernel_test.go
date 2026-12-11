package kernel

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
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
			if len(got) != 26 {
				t.Fatalf("%d imports", len(got))
			}
			if err := sameImports(got, imports()); err != nil {
				t.Fatal(err)
			}
			changed := append([]engine.FuncImport(nil), got...)
			for i, f := range changed {
				if f.Name == "commit" {
					changed[i].Params = f.Params[:1] // a kernel before Part B (no step handed)
				}
			}
			err = sameImports(changed, imports())
			if err == nil || !strings.Contains(err.Error(), "skein_store.commit(i32) -> (i32); this host defines skein_store.commit(i32, i32, i32) -> (i32)") {
				t.Fatalf("%v", err)
			}
			if _, err := NewEngine(b.New(), enginetest.EmptyModule()); err == nil || !strings.Contains(err.Error(), "env.x() -> (); this host defines no such import") {
				t.Fatalf("a module with other imports: %v", err)
			}
		})
	}
}

// A minimal instance: its first step made (the `image` op), its newest step, routes, a refused check
// (kernel.test.js test 1), over the real store.
func TestGenesis(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w, _ := se.Writer("a")
			if err := k.Open(w, quiet); err != nil {
				t.Fatal(err)
			}
			first := genesis(t, k, "a", []any{row}, nil)
			if !newest(t, k).Equals(first) {
				t.Fatal("the first step is not the newest")
			}
			if ok, err := store.Made(w); err != nil || !ok {
				t.Fatalf("made %v %v", ok, err)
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
			// The first step declared the kernel's fuel compiler: the one this host carries (fuelwasm).
			fr := ok(t)(k.Events(map[string]any{"name": "kernel/fuel", "latest": true})).([]any)
			if len(fr) != 1 || !bytes.Equal(asMap(t, asMap(t, fr[0])["record"])["compiler"].([]byte), fuelwasm.CID()) {
				t.Fatalf("kernel/fuel %v, want the compiler %x", fr, fuelwasm.CID())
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
				t.Fatal("two instances, one first step")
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
			if !newest(t, k).Equals(tips["a"]) {
				t.Fatal("a's newest step")
			}
			k.Close()
			va, _ := se.View("a")
			if err := k.OpenView(va, quiet); err != nil {
				t.Fatal(err)
			}
			if !newest(t, k).Equals(tips["a"]) {
				t.Fatal("a's newest step on the view")
			}
			for _, op := range []string{"commit", "due", "image", "put", "putblock"} {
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
			r, err := k.Routes()
			if err != nil || r.Error != "no store open" {
				t.Fatalf("%+v %v", r, err)
			}
			// Reopened on the OTHER instance.
			if err := k.Open(wb, quiet); err != nil {
				t.Fatal(err)
			}
			if !newest(t, k).Equals(tips["b"]) {
				t.Fatal("b's newest step")
			}
			k.Close()
			if k.Dead() != nil {
				t.Fatal(k.Dead())
			}
		})
	})
}

// refusingCommit: a writer whose commit of a batch settling a step fails (the store's error, not a
// lost condition); other batches (a put's) are written.
type refusingCommit struct {
	store.Store
	step bool
}

func (r *refusingCommit) Begin() error { r.step = false; return r.Store.Begin() }
func (r *refusingCommit) Commit() error {
	if r.step {
		r.step = false
		r.Store.Rollback()
		return errors.New("disk on fire")
	}
	return r.Store.Commit()
}
func (r *refusingCommit) Chain(p store.ChainPart) error {
	return r.Store.(store.Conditional).Chain(p)
}
func (r *refusingCommit) Hold(rs ...store.Range) error {
	return r.Store.(store.Conditional).Hold(rs...)
}
func (r *refusingCommit) Step(st store.Step) error {
	r.step = true
	return r.Store.(store.Conditional).Step(st)
}

// WP-K2: the store fails the write (the first step's) → the frame `failed` ERR_NOT_APPENDED, nothing
// written; the kernel answers it to the ops that write (image, due) until closed.
func TestWriteFailed(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w, _ := se.Writer("a")
			if err := k.Open(&refusingCommit{Store: w}, quiet); err != nil {
				t.Fatal(err)
			}
			g := asCID(t, ok(t)(k.Op("put", map[string]any{"kind": "genesis", "identity": identity, "handle": "a", "routes": []any{row}})))
			img := map[string]any{"image": g, "time": []any{1, 0}}
			r, err := k.Op("image", img)
			if err != nil || r.Error != "Store" || r.Failed == nil || r.Failed.Code != FailedNotAppended {
				t.Fatalf("%+v %v", r, err)
			}
			for _, f := range []func() (Reply, error){func() (Reply, error) { return k.Op("due", dueArg(g)) }, func() (Reply, error) { return k.Op("image", img) }} {
				r, err := f()
				if err != nil || r.Failed == nil || r.Failed.Code != FailedNotAppended {
					t.Fatalf("%+v %v", r, err)
				}
			}
			if ks, _ := w.Keys(nil, nil, 0, false); len(ks) != 0 {
				t.Fatalf("%d keys written", len(ks))
			}
			k.Close()
			if k.Dead() != nil {
				t.Fatal(k.Dead())
			}
		})
	})
}

// skein_boot through the engine of images/default installing the fixture app txstatus: first the
// entry it needs (nothing written), then made (its answer names no `own_chain`: the node is gone);
// opened. A refusal writes nothing.
func TestBoot(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			src, _ := se.Writer("boot/1")
			dst, _ := se.Writer("ts")
			img := image(t, src, `{"install": ["../txstatus"]}`)
			ans, err := k.Boot(src, dst, bootArgs(img, map[string]any{}, "ts"), quiet)
			if err != nil {
				t.Fatal(err)
			}
			need, _ := dagcbor.Map(ans)
			if l, _ := need["need"].([]any); len(l) != 1 || l[0] != "../txstatus" {
				t.Fatalf("%v", need)
			}
			if has, _ := store.Made(dst); has {
				t.Fatal("a need wrote a step")
			}
			app := walk(t, src, root+"/kernel-zig/test/call/txstatus")
			args := bootArgs(img, map[string]any{"../txstatus": app}, "ts")
			ans, err = k.Boot(src, dst, args, quiet)
			if err != nil {
				t.Fatal(err)
			}
			made, _ := dagcbor.Map(ans)
			if _, gone := made["own_chain"]; gone || len(made["apps"].([]any)) != 1 {
				t.Fatalf("%v", made)
			}
			// Nothing open after: a writer opens; the first step made (kernel-app stage 4: one step,
			// tick 1, of the image's thread).
			if err := k.Open(dst, quiet); err != nil {
				t.Fatal(err)
			}
			first := asMap(t, ok(t)(k.Events(map[string]any{"name": "kernel/step", "latest": true})).([]any)[0])
			if v := asMap(t, first["version"]); toInt(v["tick"]) != 1 {
				t.Fatalf("first step %v", first)
			}
			// The first step (§4.3 2): no parent; ended; method kernel.genesis; at the boot call's
			// time; its thread opened by the image ({kind: thread, arrival: {image}}); the image
			// record's identity and handle stated as the instance's facts.
			if steps := ok(t)(k.Events(map[string]any{"name": "kernel/step"})).([]any); len(steps) != 1 {
				t.Fatalf("%d steps after the boot", len(steps))
			}
			st := asMap(t, first["record"])
			if _, has := st["parent"]; has || st["ended"] != true {
				t.Fatalf("first step %v", st)
			}
			part := asMap(t, ok(t)(k.Get(asCID(t, st["kernel"]))))
			if part["method"] != "kernel.genesis" || toInt(part["at"]) != 1764547200000 {
				t.Fatalf("first step's kernel part %v", part)
			}
			opening := asMap(t, ok(t)(k.Get(asCID(t, st["thread"]))))
			if arr := asMap(t, opening["arrival"]); opening["kind"] != "thread" || len(arr) != 1 || !asCID(t, arr["image"]).Equals(asCID(t, made["genesis"])) {
				t.Fatalf("opening %v", opening)
			}
			self := func(name string) map[string]any {
				t.Helper()
				rows := ok(t)(k.Events(map[string]any{"name": name, "latest": true})).([]any)
				if len(rows) != 1 || toInt(asMap(t, asMap(t, rows[0])["version"])["tick"]) != 1 {
					t.Fatalf("%s: %v", name, rows)
				}
				return asMap(t, asMap(t, rows[0])["record"])
			}
			if !bytes.Equal(self("kernel/identity")["key"].([]byte), identity) || self("kernel/handle")["handle"] != "ts" {
				t.Fatal("the instance's self facts")
			}
			if !asCID(t, ok(t)(k.Head("main"))).Equals(asCID(t, made["tree"])) {
				t.Fatal("head main")
			}
			found := false
			for _, r := range asMap(t, ok(t)(k.Routes()))["rows"].([]any) {
				found = found || asMap(t, r)["path"] == "/txstatus/submit"
			}
			if !found {
				t.Fatal("no /txstatus/submit row")
			}
			k.Close()

			// Into an instance: refused, nothing changed.
			var ref *Refusal
			if _, err := k.Boot(src, dst, args, quiet); !errors.As(err, &ref) || ref.Text != "dst not empty: it has a step" {
				t.Fatalf("%v", err)
			}
			// A refused image (no etc/routes.json) leaves no step.
			bad, _ := se.Writer("bad")
			_, err = k.Boot(src, bad, bootArgs([]any{map[string]any{"path": "x", "mode": "100644", "blob": gitBlob(t, src, []byte("x"))}}, map[string]any{}, "bad"), quiet)
			if !errors.As(err, &ref) || !strings.Contains(ref.Text, "etc/routes.json") {
				t.Fatalf("%v", err)
			}
			if has, _ := store.Made(bad); has {
				t.Fatal("a refusal wrote a step")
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
			s := mem.New()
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
	for n, f := range fuels {
		if f != passFuel {
			t.Fatalf("fuel of next.wasm's pass on %s: %v, want %d (pinned): %v", n, f, passFuel, fuels)
		}
	}
}

// passFuel: the fuel of this kernel call of next.wasm's `pass` (its input: this test's instance), the same
// number on every backend.
const passFuel = int64(20953)

// clockFuel, clockRead: a call of clock.wasm at `now` 1 — its fuel and its two clock readings, pinned here
// and in the kernel's own native tests (kernel-zig/src/runtime_test.zig CLOCK_FUEL, CLOCK_READ): one count
// on every host.
const (
	clockFuel = int64(80517)
	clockRead = "1000020 1080031"
)

// The in-step clock advances with fuel: clock.wasm reads the clock, counts a loop of 10000, reads again
// (kernel-zig/test/call/clock.zig). The second reading is the first plus at least the loop's fuel; the
// same call reads the same times again, and its fuel and readings are the pinned ones, on every backend.
func TestClockAdvancesWithFuel(t *testing.T) {
	prog := readFile(t, "kernel-zig/test/call/clock.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		k := newKernel(t, e)
		defer k.Close()
		w, _ := mem.New().Writer("a")
		if err := k.Open(w, quiet); err != nil {
			t.Fatal(err)
		}
		genesis(t, k, "a", []any{row}, nil)
		p := putProgram(t, k, "clock", prog, nil)
		var got []string
		for range 2 {
			r := asMap(t, ok(t)(k.CallProgram(map[string]any{"program": p, "fn": "f", "arg": []byte{}, "now": 1})))
			if r["ok"] != true {
				t.Fatalf("%v", r)
			}
			if r["fuel"] != clockFuel {
				t.Fatalf("clock.wasm's fuel: %v, want %d (pinned)", r["fuel"], clockFuel)
			}
			res, _ := r["result"].([]byte)
			got = append(got, string(res))
		}
		if got[0] != got[1] {
			t.Fatalf("the same call read other times: %q, %q", got[0], got[1])
		}
		var t0, t1 int64
		if _, err := fmt.Sscanf(got[0], "%d %d", &t0, &t1); err != nil {
			t.Fatalf("%q: %v", got[0], err)
		}
		if t1-t0 < 10000 {
			t.Fatalf("the clock moved %d ns over a loop of 10000: %q", t1-t0, got[0])
		}
		if got[0] != clockRead {
			t.Fatalf("clock.wasm read %q, want %q (pinned)", got[0], clockRead)
		}
	})
}

// taggedRefused: what a call of a program the fuel compiler refuses records — the same text on every
// host (kernel-zig/src/runtime_test.zig TAGGED_REFUSED).
const taggedRefused = "call f: WebAssembly.compile(): a wasm feature the fuel compiler does not count (exceptions, GC, typed function references, memory64, components)"

// A program the fuel compiler refuses (a tag section: exceptions) installs, and its first run fails
// with the compiler's text, on every backend; the kernel copy lives on.
func TestRefusedProgramFailsAtRun(t *testing.T) {
	tagged := []byte{0, 0x61, 0x73, 0x6d, 1, 0, 0, 0, 1, 4, 1, 0x60, 0, 0, 13, 3, 1, 0, 0}
	eachEngine(t, func(t *testing.T, e *Engine) {
		k := newKernel(t, e)
		defer k.Close()
		w, _ := mem.New().Writer("a")
		if err := k.Open(w, quiet); err != nil {
			t.Fatal(err)
		}
		genesis(t, k, "a", []any{row}, nil)
		p := putProgram(t, k, "tagged", tagged, nil)
		r := asMap(t, ok(t)(k.CallProgram(map[string]any{"program": p, "fn": "f", "arg": []byte{}, "now": 1})))
		if r["ok"] != false || r["error"] != taggedRefused || r["fuel"] != int64(0) {
			t.Fatalf("%v, want %q", r, taggedRefused)
		}
		if k.Dead() != nil {
			t.Fatal(k.Dead())
		}
	})
}

// Program instances are closed after each run; a program is compiled once per Engine for every
// kernel; one compiled kernel, instantiated twice, two independent instances.
func TestProgramInstancesClosed(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		s := mem.New()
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
		if newest(t, ks[0]).Equals(newest(t, ks[1])) {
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
		s := mem.New()
		k := newKernel(t, e)
		w, _ := s.Writer("a")
		if err := k.Open(w, quiet); err != nil {
			t.Fatal(err)
		}
		genesis(t, k, "a", []any{row}, nil)
		k.Close()
		w2, _ := s.Writer("a")
		if err := k.Open(failingStore{w2}, quiet); err != nil {
			t.Fatal(err) // the open reads no block (the instance's self is read per frame, from its facts)
		}
		_, err := k.Routes()
		if !errors.Is(err, ErrDead) || !strings.Contains(err.Error(), "skein_store.get: disk on fire") {
			t.Fatalf("%v", err)
		}
		if k.Dead() == nil {
			t.Fatal("not dead")
		}
		if _, err := k.Routes(); !errors.Is(err, ErrDead) {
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
		newest(t, k2)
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
	k.peers.Wallet = func(f []byte, _ func(int) ([]byte, error)) ([]byte, error) { seen = f; return []byte{9, 9}, nil }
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

// N kernels on N goroutines, each its own instance; -race clean.
func TestConcurrentKernels(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	eachEngine(t, func(t *testing.T, e *Engine) {
		s := mem.New()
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
