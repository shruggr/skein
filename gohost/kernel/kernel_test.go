package kernel

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The import table is the kernel's import list; a kernel whose imports differ is refused at its
// first use, named.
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
			if len(got) != 22 {
				t.Fatalf("%d imports", len(got))
			}
			if err := sameImports(got, imports()); err != nil {
				t.Fatal(err)
			}
			changed := append([]engine.FuncImport(nil), got...)
			for i, f := range changed {
				if f.Name == "key_put" {
					changed[i].Params = f.Params[:1] // a kernel whose key_put takes other arguments
				}
			}
			err = sameImports(changed, imports())
			if err == nil || !strings.Contains(err.Error(), "skein_store.key_put(i32) -> (i32); this host defines skein_store.key_put(i32, i32, i32, i32, i32) -> (i32)") {
				t.Fatalf("%v", err)
			}
			// A kernel whose imports differ is refused at its first use (plan-ka-kernelcode K-D10), named.
			e, err := NewEngine(b.New())
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			empty := enginetest.EmptyModule()
			if _, err := e.NewKernel(fuel.RawCID(empty), func() ([]byte, error) { return empty, nil }); err == nil || !strings.Contains(err.Error(), "env.x() -> (); this host defines no such import") {
				t.Fatalf("a module with other imports: %v", err)
			}
		})
	}
}

// A minimal instance: its first step made (the {image} arrival), its newest step, routes, a refused
// request (kernel.test.js test 1), over the real store.
func TestGenesis(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w := mustWriter(t, se, "a")
			first := made(t, k, w, spec("a", []any{row}), quiet)
			if !newest(t, w).Equals(first.CID) {
				t.Fatal("the first step is not the newest")
			}
			if ok, err := store.Made(w); err != nil || !ok {
				t.Fatalf("made %v %v", ok, err)
			}
			routes, err := store.LatestUnder(w, "kernel/route/")
			if err != nil || len(routes) != 1 || record(t, w, routes[0].Record)["path"] != "/kernel/head" {
				t.Fatalf("routes %v %v", routes, err)
			}
			v := mustView(t, se, "a")
			defer v.Close()
			r := pass(t, k, v, request("GET", "/nothing", nil), time.Unix(2, 0), quiet)
			if ref := refusalOf(r.Response); ref["status"] != int64(404) || ref["code"] != "ERR_NOT_FOUND" || r.Step != nil {
				t.Fatalf("check %+v %v", r, ref)
			}
			// The first step declared the kernel's fuel compiler: the one this host carries (fuelwasm).
			fr, ok, err := store.Latest(w, "kernel/fuel")
			if err != nil || !ok || !bytes.Equal(record(t, w, fr.Record)["compiler"].([]byte), fuel.RawCID(fuelwasm.Bytes())) {
				t.Fatalf("kernel/fuel %v, want the compiler %x", fr, fuel.RawCID(fuelwasm.Bytes()))
			}
			var ref *Refusal
			if _, err := k.Enter(w, frame(t, map[string]any{"nonsense": nil}, time.Unix(3, 0)), nil, quiet); !errors.As(err, &ref) || ref.Text != "enter: an arrival is one of {request}, {due}, {answer}, {image}" {
				t.Fatalf("%v", err)
			}
			if k.Dead() != nil {
				t.Fatal(k.Dead())
			}
		})
	})
}

// refusingCommit: a writer whose commit of a batch settling a step fails (the store's error, not a
// lost condition); other batches are written.
type refusingCommit struct {
	store.Writer
	step bool
}

func (r *refusingCommit) Begin() error { r.step = false; return r.Writer.Begin() }
func (r *refusingCommit) Commit() error {
	if r.step {
		r.step = false
		r.Writer.Rollback()
		return errors.New("disk on fire")
	}
	return r.Writer.Commit()
}
func (r *refusingCommit) Step(st store.Step) error {
	r.step = true
	return r.Writer.Step(st)
}

// The store fails the write (the first step's): the write fails with the store's error and nothing
// is written; the kernel lives on, and the same image called again builds the same first step (the
// instance is still not made). (The kernel never writes, plan-ka-stage5 D-4: there is no `failed`
// state for it to answer after.)
func TestWriteFailed(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			w := &refusingCommit{Writer: mustWriter(t, se, "a")}
			b := imagetest.MustBuild(t, spec("a", []any{row}))
			in := frame(t, b.Arrival(), time.Unix(1, 0))
			en, err := k.Enter(w, in, b.Given, quiet)
			if err != nil || en.Step == nil {
				t.Fatalf("%+v %v", en, err)
			}
			if err := write(w, en); err == nil || err.Error() != "disk on fire" {
				t.Fatalf("%v", err)
			}
			if ks, _ := w.Keys(nil, nil, 0, false); len(ks) != 0 {
				t.Fatalf("%d keys written", len(ks))
			}
			if k.Dead() != nil {
				t.Fatal(k.Dead())
			}
			again, err := k.Enter(w, in, b.Given, quiet)
			if err != nil || !bytes.Equal(again.Step, en.Step) {
				t.Fatalf("the image again: %+v %v", again, err)
			}
		})
	})
}

// The {image} arrival of images/default installing the fixture app txstatus (the given side a walk
// of the folders, as the boot maker hands it): first the entry it needs (nothing written), then
// made. A refusal writes nothing.
func TestBoot(t *testing.T) {
	eachEngine(t, func(t *testing.T, e *Engine) {
		eachStore(t, func(t *testing.T, se store.Engine) {
			k := newKernel(t, e)
			dst := mustWriter(t, se, "ts")
			given := map[string][]byte{}
			img := image(t, given, `{"install": ["../chain", "../txstatus"]}`)
			at := time.Unix(1764547200, 0)
			need, err := k.Enter(dst, frame(t, map[string]any{"image": bootInput(given, img, map[string]any{}, "ts")}, at), given, quiet)
			if err != nil || need.Response == nil || need.Response.Status != 200 || need.Step != nil {
				t.Fatalf("%+v", need)
			}
			nm, _ := dagcbor.Map(need.Response.Body)
			if l, _ := nm["need"].([]any); len(l) != 2 || l[0] != "../chain" || l[1] != "../txstatus" {
				t.Fatalf("%v", nm)
			}
			if has, _ := store.Made(dst); has {
				t.Fatal("a need wrote a step")
			}
			chainApp := walk(t, given, root+"/kernel-zig/test/boot/chain")
			app := walk(t, given, root+"/kernel-zig/test/call/txstatus")
			input := bootInput(given, img, map[string]any{"../chain": chainApp, "../txstatus": app}, "ts")
			arrival := map[string]any{"image": input}
			en, _, err := run(k, dst, frame(t, arrival, at), given, quiet, 4)
			if err != nil || en.Step == nil {
				t.Fatalf("%+v %v", en, err)
			}
			// The first step made (kernel-app stage 4: one step, tick 1, of the image's thread).
			first, ok, err := store.FirstStep(dst)
			if err != nil || !ok || first.Tick != 1 || !newest(t, dst).Equals(first.CID) {
				t.Fatalf("first step %+v %v", first, err)
			}
			// The first step (§4.3 2): no parent; ended; method kernel.genesis; at the boot call's
			// time; its thread opened by the image ({kind: thread, arrival: {image}}: the image
			// record the kernel made from the input); the instance's identity and handle stated as
			// its facts.
			if steps, _ := store.Under(dst, store.StepFact); len(steps) != 1 {
				t.Fatalf("%d steps after the boot", len(steps))
			}
			if first.Parent.Defined() || !first.Ended {
				t.Fatalf("first step %+v", first)
			}
			part := record(t, dst, first.Kernel)
			if part["method"] != "kernel.genesis" || first.At != 1764547200000 || first.Fuel != 0 {
				t.Fatalf("first step %+v, its kernel part %v", first, part)
			}
			opening := record(t, dst, first.Thread)
			arr := asMap(t, opening["arrival"])
			if opening["kind"] != "thread" || len(arr) != 1 {
				t.Fatalf("opening %v", opening)
			}
			genesis := record(t, dst, asCID(t, arr["image"]))
			if genesis["kind"] != "genesis" || genesis["handle"] != "ts" {
				t.Fatalf("the opening's image %v", genesis)
			}
			self := func(name string) map[string]any {
				t.Helper()
				f, ok, err := store.Latest(dst, name)
				if err != nil || !ok || f.Tick != 1 {
					t.Fatalf("%s: %+v %v", name, f, err)
				}
				return record(t, dst, f.Record)
			}
			if !bytes.Equal(self("kernel/identity")["key"].([]byte), identity) || self("kernel/handle")["handle"] != "ts" {
				t.Fatal("the instance's self facts")
			}
			if h, ok, _ := store.Latest(dst, "kernel/head/main"); !ok || !h.Record.Equals(asCID(t, genesis["tree"])) {
				t.Fatal("head main")
			}
			// The two apps installed (the chain app, then txstatus) and the kernel's own (what boot.Apps reads from the first step; the
			// image's etc/kernel.wasm: plan-ka-kernelcode).
			var apps []string
			for _, f := range first.Facts {
				if strings.HasPrefix(f, "kernel/head/") && strings.HasSuffix(f, "/app") {
					apps = append(apps, f)
				}
			}
			slices.Sort(apps) // the statement order is the kernel's test (runtime_test, plan-ka-kernelcode 11)
			if strings.Join(apps, ",") != "kernel/head/chain/app,kernel/head/kernel/app,kernel/head/txstatus/app" {
				t.Fatalf("apps %v", apps)
			}
			if _, ok, _ := store.Latest(dst, "kernel/route/path/"+hex.EncodeToString([]byte("/txstatus/submit"))); !ok {
				t.Fatal("no /txstatus/submit row")
			}

			// Into an instance: refused, nothing changed.
			var ref *Refusal
			tip := newest(t, dst)
			again, _, err := run(k, dst, frame(t, arrival, at), given, quiet, 4)
			if err != nil || again.Step != nil || refusalOf(again.Response)["status"] != int64(409) || refusalOf(again.Response)["code"] != "ERR_MADE" || refusalOf(again.Response)["reason"] != "dst not empty: it has a step" {
				t.Fatalf("%+v", again)
			}
			if !newest(t, dst).Equals(tip) {
				t.Fatal("a refused image wrote")
			}
			// A refused image (no etc/routes.json) leaves no step.
			bad := mustWriter(t, se, "bad")
			badIn := bootInput(given, []any{map[string]any{"path": "x", "mode": "100644", "blob": gitBlob(given, []byte("x"))}}, map[string]any{}, "bad")
			r, _, err := run(k, bad, frame(t, map[string]any{"image": badIn}, at), given, quiet, 4)
			if ref := refusalOf(r.Response); err != nil || r.Step != nil || ref["code"] != "ERR_IMAGE" || !strings.Contains(ref["reason"].(string), "etc/routes.json") {
				t.Fatalf("%+v %v", r, ref)
			}
			if has, _ := store.Made(bad); has {
				t.Fatal("a refusal wrote a step")
			}
			// A boot input that is not dag-cbor: the call fails (the kernel's text: its decoder's
			// error), nothing made; the kernel lives on.
			junk := cidOfCBOR([]byte{0xff})
			given[string(junk.Bytes())] = []byte{0xff}
			if _, err := k.Enter(bad, frame(t, map[string]any{"image": junk}, at), given, quiet); !errors.As(err, &ref) || ref.Text != "Cbor" || k.Dead() != nil {
				t.Fatalf("an input that is not dag-cbor: %v (dead: %v)", err, k.Dead())
			}
			if has, _ := store.Made(bad); has {
				t.Fatal("a failed call wrote a step")
			}
		})
	})
}

func cidOfCBOR(b []byte) cid.Cid {
	c, _ := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	return c
}

// ------------------------------------------------------------------ programs through a read route (D-8)

// readRow: a read row at path whose handler is fn ("<app>.<role>.<fn>").
func readRow(path, fn string) map[string]any {
	return map[string]any{"kind": "read", "path": path, "role": "anyone", "handler": fn}
}

// app1: an app of one program (role "main", the program named name).
func app1(app, name string, wasm []byte) imagetest.App {
	return imagetest.App{Name: app, Programs: []imagetest.Program{{Role: "main", Name: name, Wasm: wasm}}}
}

// ran: a GET of path on k over st — a read row's program run — its answer: 200 with the handler's
// body, or 500 with the kernel's {error} (the run failed, or answered no {status, body}).
func ran(t testing.TB, k *Kernel, st store.Store, path string) (int64, map[string]any) {
	t.Helper()
	e := pass(t, k, st, request("GET", path, nil), time.Unix(0, 1_000_000), quiet)
	if e.Response == nil || e.Step != nil {
		t.Fatalf("a read of %s: %+v", path, e)
	}
	m, err := dagcbor.Map(e.Response.Body)
	if err != nil {
		t.Fatalf("a read of %s: %d %q", path, e.Response.Status, e.Response.Body)
	}
	return e.Response.Status, m
}

// stepRow: a request row at path (role anyone, its check next.wasm's `pass`: the app next installed)
// whose handler is fn ("<app>.<role>.<fn>"): the program runs as the thread's handler step, which
// records its fuel and keeps its stderr.
func stepRow(path, fn string) map[string]any {
	return map[string]any{"kind": "request", "path": path, "role": "anyone", "checks": []any{"next.main.pass"}, "handler": fn}
}

// handled: a POST of path with body on k over the writer w (the admitting step written; one body, one
// request, one thread), then its handler — the
// thread's due call at 1 ms (the old `call`'s `now` 1) — written: the settled step that ran the program
// (its `fuel`) and its kernel part (its end, its stderr).
func handled(t testing.TB, k *Kernel, w store.Writer, path string, body []byte) (store.SettledStep, map[string]any) {
	t.Helper()
	at := time.Unix(0, 1_000_000)
	e := enter(t, k, w, request("POST", path, body), at, quiet)
	if e.Step == nil {
		t.Fatalf("POST %s admitted nothing: %+v %s", path, e.Response, bodyOf(e.Response))
	}
	if _, _, err := run(k, w, frame(t, map[string]any{"due": e.Thread}, at), nil, quiet, -1); err != nil {
		t.Fatal(err)
	}
	st, ok, err := store.ThreadStep(w, e.Thread)
	if err != nil || !ok {
		t.Fatalf("thread %s: %v", e.Thread, err)
	}
	return st, record(t, w, st.Kernel)
}

// noAnswer: what a read row's program that ran and wrote no {status, body} is answered.
const noAnswer = "the read's handler answered no {status, body}"

// A program (next.wasm's read handler) and every trap class through the kernel, on each backend —
// each run by a read row, its failure the 500 {error} the kernel answers.
func TestProgramsAndTraps(t *testing.T) {
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	apps := []imagetest.App{imagetest.Next(next), app1("empty", "empty", enginetest.EmptyModule())}
	rows := []any{row, readRow("/next", "next.main.read"), readRow("/empty", "empty.main.f"), stepRow("/pass", "next.main.handle")}
	for i, c := range enginetest.TrapCases {
		name := fmt.Sprintf("trap%d", i)
		apps = append(apps, app1(name, "trap", c.Module()))
		rows = append(rows, readRow("/"+name, name+".main.f"))
	}
	fuels := map[string]any{}
	es, names := allEngines(t)
	for i, e := range es {
		t.Run(names[i], func(t *testing.T) {
			k := newKernel(t, e)
			w := mustWriter(t, mem.New(), "a")
			made(t, k, w, spec("a", rows, apps...), quiet)
			if st, body := ran(t, k, w, "/next"); st != 200 || body["read"] != "/next" {
				t.Fatalf("%d %v", st, body)
			}
			st, kp := handled(t, k, w, "/pass", nil)
			if _, done := asMap(t, kp["end"])["done"]; !done {
				t.Fatalf("the handler step did not end done: %v", kp["end"])
			}
			fuels[names[i]] = st.Fuel
			for j, c := range enginetest.TrapCases {
				t.Run(c.Name, func(t *testing.T) {
					st, body := ran(t, k, w, fmt.Sprintf("/trap%d", j))
					if st != 500 || body["error"] != c.Text {
						t.Fatalf("%d %v, want %q", st, body, c.Text)
					}
				})
			}
			// The empty program runs and returns: it wrote no answer (no failure).
			if st, body := ran(t, k, w, "/empty"); st != 500 || body["error"] != noAnswer {
				t.Fatalf("%d %v", st, body)
			}
			if k.Dead() != nil || len(k.guests) != 0 {
				t.Fatalf("dead %v, %d program instances left", k.Dead(), len(k.guests))
			}
		})
	}
	for n, f := range fuels {
		if f != passFuel {
			t.Fatalf("fuel of next.wasm's handler step on %s: %v, want %d (pinned): %v", n, f, passFuel, fuels)
		}
	}
}

// passFuel: the fuel of next.wasm run as the handler `next.main.handle` of a POST /pass (the handler
// step's recorded `fuel`, at 1 ms; that test's instance), the same number on every backend. It was
// 20953 for the kernel's `call` of next.wasm's `pass` (a call input {kind: "call", fn: "pass", arg}
// and the call branch writing {pass: null}); that op is gone (plan-ka-stage5 D-8) and next.wasm has
// no `pass` in step mode, so the program is pinned as a handler: it reads the step input (kind step,
// class handle, method start, fields, the arrival with the whole request record) and runs start's
// `handle` branch over the path to its done answer — more input decoded and more code run. 44576
// until plan-ka-step-context, whose step input holds no `at` and no `self`: less input decoded.
// 40017 until the chain facts (next.wasm without its chain-source reads: less code).
const passFuel = int64(39985)

// clockFuel, clockRead: clock.wasm run as a handler step at 1 ms — its fuel (the step's `fuel`) and its
// two clock readings (the step's kept stderr), pinned here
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
		w := mustWriter(t, mem.New(), "a")
		made(t, k, w, spec("a", []any{row, readRow("/clock", "clock.main.f"), stepRow("/clockstep", "clock.main.f")}, app1("clock", "clock", prog), imagetest.Next(readFile(t, "kernel-zig/test/call/next.wasm"))), quiet)
		// clock.wasm run by the read row returns with an empty stdout (its readings go to stderr): no
		// {status, body}, the kernel answers that.
		if st, body := ran(t, k, w, "/clock"); st != 500 || body["error"] != noAnswer || k.Dead() != nil {
			t.Fatalf("%d %v %v", st, body, k.Dead())
		}
		// Twice as a handler step at 1 ms: the same fuel and the same readings, the pinned ones (its
		// output is no step output, so each step ends failed; its fuel and stderr are kept).
		for i := range 2 {
			st, kp := handled(t, k, w, "/clockstep", []byte{byte(i)})
			if st.Fuel != clockFuel {
				t.Fatalf("clock.wasm's fuel: %v, want %d (pinned)", st.Fuel, clockFuel)
			}
			ec, ok := kp["stderr"].(cid.Cid)
			if !ok {
				t.Fatalf("no stderr kept: %v", kp)
			}
			b, _, err := w.Get(ec.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			v, err := dagcbor.Decode(b)
			got, _ := v.([]byte)
			if err != nil || string(got) != clockRead {
				t.Fatalf("clock.wasm's readings: %q, want %q (pinned)", got, clockRead)
			}
			var t0, t1 int64
			if _, err := fmt.Sscanf(string(got), "%d %d", &t0, &t1); err != nil || t1-t0 < 10000 {
				t.Fatalf("the clock did not advance with fuel: %q", got)
			}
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
		w := mustWriter(t, mem.New(), "a")
		made(t, k, w, spec("a", []any{row, readRow("/tagged", "tagged.main.f"), stepRow("/taggedstep", "tagged.main.f")}, app1("tagged", "tagged", tagged), imagetest.Next(readFile(t, "kernel-zig/test/call/next.wasm"))), quiet)
		st, body := ran(t, k, w, "/tagged")
		if st != 500 || body["error"] != taggedRefused {
			t.Fatalf("%d %v, want %q", st, body, taggedRefused)
		}
		if k.Dead() != nil {
			t.Fatal(k.Dead())
		}
		// Run as a handler step it is refused before it runs: the step records fuel 0.
		if st, _ := handled(t, k, w, "/taggedstep", nil); st.Fuel != 0 {
			t.Fatalf("the refused run's fuel: %v, want 0", st.Fuel)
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
		var ws [2]store.Writer
		for i := range ks {
			ks[i] = newKernel(t, e)
			h := []string{"a", "b"}[i]
			ws[i] = mustWriter(t, s, h)
			made(t, ks[i], ws[i], spec(h, []any{row, readRow("/r", "next.main.read")}, imagetest.Next(next)), quiet)
		}
		compiled := e.compiled.Load()
		for n := 0; n < 200; n++ {
			for i, k := range ks {
				if st, body := ran(t, k, ws[i], "/r"); st != 200 {
					t.Fatalf("%d %v", st, body)
				}
			}
		}
		if e.live.Load() != 0 || len(ks[0].guests)+len(ks[1].guests) != 0 {
			t.Fatalf("%d program instances alive", e.live.Load())
		}
		if got := e.compiled.Load() - compiled; got > 1 {
			t.Fatalf("next.wasm compiled %d more times", got)
		}
		if newest(t, ws[0]).Equals(newest(t, ws[1])) {
			t.Fatal("two kernels, one state")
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
		made(t, k, mustWriter(t, s, "a"), spec("a", []any{row}), quiet)
		in := frame(t, request("GET", "/nothing", nil), time.Unix(2, 0))
		_, err := k.Enter(failingStore{mustWriter(t, s, "a")}, in, nil, quiet)
		if !errors.Is(err, ErrDead) || !strings.Contains(err.Error(), "skein_store.get: disk on fire") {
			t.Fatalf("%v", err)
		}
		if k.Dead() == nil {
			t.Fatal("not dead")
		}
		if _, err := k.Enter(mustWriter(t, s, "a"), in, nil, quiet); !errors.Is(err, ErrDead) {
			t.Fatalf("%v", err)
		}
		k.Discard()
		if !errors.Is(k.Dead(), ErrDiscarded) {
			t.Fatal(k.Dead())
		}
		k2 := newKernel(t, e)
		if r, err := k2.Enter(mustWriter(t, s, "a"), in, nil, quiet); err != nil || refusalOf(r.Response)["code"] != "ERR_NOT_FOUND" {
			t.Fatalf("%+v %v", r, err)
		}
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
		for g := range ks {
			ks[g] = newKernel(t, e)
			h := string(rune('a' + g))
			made(t, ks[g], mustWriter(t, s, h), spec(h, []any{row, readRow("/r", "next.main.read")}, imagetest.Next(next)), quiet)
		}
		var wg sync.WaitGroup
		errs := make(chan error, n)
		for g := range ks {
			wg.Add(1)
			go func(k *Kernel, h string) {
				defer wg.Done()
				for i := 0; i < 20; i++ {
					v, err := s.View(h)
					if err != nil {
						errs <- err
						return
					}
					in, _ := dagcbor.Encode(map[string]any{"arrival": request("GET", "/r", nil), "time": int64(1_000_000)})
					r, err := k.Enter(v, in, nil, quiet)
					v.Close()
					if err != nil || r.Response == nil || r.Response.Status != 200 {
						errs <- errors.Join(err, fmt.Errorf("%+v", r))
						return
					}
				}
			}(ks[g], string(rune('a'+g)))
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})
}
