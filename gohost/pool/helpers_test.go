package pool

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/signer"
	"github.com/shruggr/skein/gohost/signerwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// The repository root (gohost/pool → ..).
var root = filepath.Join("..", "..")

// The secp256k1 generator, compressed: a valid identity key (as kernel.test.js).
var identity, _ = hex.DecodeString("0279be667ef9dcbbac55a06295ce870b07029bfcdb2dce28d959f2815b16f81798")

// One Engine per backend for the whole package.
var (
	enginesOnce sync.Once
	engines     []*kernel.Engine
	signers     = map[*kernel.Engine]*signer.Signer{} // skein's signer on each Engine's runtime
	engineNames []string
	enginesErr  error
)

func allEngines(t testing.TB) ([]*kernel.Engine, []string) {
	enginesOnce.Do(func() {
		for _, b := range enginetest.Backends() {
			rt := b.New()
			e, err := kernel.NewEngine(rt, fuelwasm.Bytes())
			if err != nil {
				enginesErr = fmt.Errorf("%s: %w", b.Name, err)
				return
			}
			if signers[e], err = signer.New(rt, signerwasm.Bytes()); err != nil {
				enginesErr = fmt.Errorf("%s: the signer: %w", b.Name, err)
				return
			}
			engines = append(engines, e)
			engineNames = append(engineNames, b.Name)
		}
	})
	if enginesErr != nil {
		t.Fatal(enginesErr)
	}
	return engines, engineNames
}

func eachEngine(t *testing.T, f func(t *testing.T, e *kernel.Engine)) {
	es, names := allEngines(t)
	for i, e := range es {
		t.Run(names[i], func(t *testing.T) { f(t, e) })
	}
}

// eachStore: the in-memory store and Pebble in a temp dir (node handle "node").
func eachStore(t *testing.T, f func(t *testing.T, s store.Engine)) {
	t.Run("mem", func(t *testing.T) { f(t, mem.New()) })
	t.Run("pebble", func(t *testing.T) { f(t, pebbleStore(t)) })
}

func pebbleStore(t testing.TB) *pebble.Engine {
	p, err := pebble.Open(t.TempDir(), pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// recorder: the store's report of every save (store.Engine.OnSave): each instance's facts, in the
// order saved (what the host's services are told, gohost/tell).
type recorder struct {
	st   store.Engine
	mu   sync.Mutex
	got  map[string][]store.Fact
	each map[string][][]store.Fact // the same, save by save
	told map[string]int            // runDue: how many of h's facts were told to the due calls
}

func (r *recorder) report(s store.Save) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.got == nil {
		r.got, r.each = map[string][]store.Fact{}, map[string][][]store.Fact{}
	}
	mine := map[string][]store.Fact{}
	for _, f := range s.Facts {
		if !f.Chain {
			r.got[f.Source] = append(r.got[f.Source], f)
			mine[f.Source] = append(mine[f.Source], f)
		}
	}
	for h, fs := range mine {
		r.each[h] = append(r.each[h], fs)
	}
}

// saves: h's facts, save by save, in the order reported.
func (r *recorder) saves(h string) [][]store.Fact {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]store.Fact(nil), r.each[h]...)
}

// of: h's facts saved.
func (r *recorder) of(h string) []store.Fact {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]store.Fact(nil), r.got[h]...)
}

// emits: h's facts of the app's own (every fact but the kernel's: the threads' facts, design 2d, and
// the admitted requests' facts `kernel/request/…`, design 2e).
func (r *recorder) emits(h string) []store.Fact {
	var out []store.Fact
	for _, f := range r.of(h) {
		if !strings.HasPrefix(f.Name, "kernel/") {
			out = append(out, f)
		}
	}
	return out
}

// facts: h's threads' steps `kernel/thread/<thread>` (stage S2: every step), in order.
func (r *recorder) facts(h string) []store.Fact { return stepsIn(r.of(h)) }

// ------------------------------------------------------------------ the host's reads by name

// onView: fn on a store view of h (Pool.View: the host's reads by name, no kernel).
func onView(t testing.TB, p *Pool, h string, fn func(v store.View)) {
	t.Helper()
	if err := p.View(context.Background(), h, func(v store.View) error { fn(v); return nil }); err != nil {
		t.Fatal(err)
	}
}

// readMap: the block c of s, decoded.
func readMap(t testing.TB, s store.Store, c cid.Cid) map[string]any {
	t.Helper()
	b, found, err := s.Get(c.Bytes())
	if err != nil || !found {
		t.Fatalf("the block %s: %v %v", c, found, err)
	}
	m, err := dagcbor.Map(b)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// versionsOf: every version of the fact name on s, oldest first (store.Under, the name exactly).
func versionsOf(t testing.TB, s store.Store, name string) []store.FactAt {
	t.Helper()
	all, err := store.Under(s, name)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.FactAt
	for _, f := range all {
		if f.Name == name {
			out = append(out, f)
		}
	}
	return out
}

// latestOn: the newest version of name on s (store.Latest), or the test fails.
func latestOn(t testing.TB, s store.Store, name string) store.FactAt {
	t.Helper()
	f, found, err := store.Latest(s, name)
	if err != nil || !found {
		t.Fatalf("%s: %v %v", name, found, err)
	}
	return f
}

// latestOf: the newest version of name on a view of h.
func latestOf(t testing.TB, p *Pool, h, name string) store.FactAt {
	t.Helper()
	var out store.FactAt
	onView(t, p, h, func(v store.View) { out = latestOn(t, v, name) })
	return out
}

// lastStep: the latest settled step of `thread` on a view of h (store.ThreadStep), decoded.
func lastStep(t testing.TB, p *Pool, h string, thread cid.Cid) map[string]any {
	t.Helper()
	var out map[string]any
	onView(t, p, h, func(v store.View) {
		st, found, err := store.ThreadStep(v, thread)
		if err != nil || !found {
			t.Fatalf("no step of %s: %v", thread, err)
		}
		out = readMap(t, v, st.CID)
	})
	return out
}

// kernelPartOf: the kernel's part a settled step links (its in, method, end, vars, fuel, …).
func kernelPartOf(t testing.TB, s store.Store, settled map[string]any) map[string]any {
	t.Helper()
	k, isCID := settled["kernel"].(cid.Cid)
	if !isCID {
		t.Fatalf("not a settled step: %v", settled)
	}
	return readMap(t, s, k)
}

// doneOf: a settled step's done value (its kernel part's end's link, read on a view of h).
func doneOf(t testing.TB, p *Pool, h string, rec map[string]any) map[string]any {
	t.Helper()
	var out map[string]any
	onView(t, p, h, func(v store.View) {
		end := asMap(t, kernelPartOf(t, v, rec)["end"])
		out = readMap(t, v, end["done"].(cid.Cid))
	})
	return out
}

// stepInvariant (stage S2, ruling 8): on a view of h, kernel/step's ticks are 1..N with no gap;
// every fact's tick has a step; each step's record is one block, under kernel/step and under
// kernel/thread/<its thread> at the same version; a `kernel/thread/<X>` at a place > 0 is a marker:
// its record X's opening.
func stepInvariant(t testing.TB, p *Pool, h string) {
	t.Helper()
	onView(t, p, h, func(v store.View) {
		byTick := map[int64]store.FactAt{}
		for i, f := range versionsOf(t, v, store.StepFact) {
			if f.Tick != int64(i+1) || f.I != 0 {
				t.Fatalf("kernel/step %d at (%d, %d)", i, f.Tick, f.I)
			}
			byTick[f.Tick] = f
		}
		for _, prefix := range []string{"kernel/", "next/", "probe/"} {
			fs, err := store.Under(v, prefix)
			if err != nil {
				t.Fatal(err)
			}
			for _, f := range fs {
				st, has := byTick[f.Tick]
				if !has {
					t.Fatalf("%s at tick %d: no step", f.Name, f.Tick)
				}
				if !strings.HasPrefix(f.Name, "kernel/thread/") {
					continue
				}
				if f.I != 0 {
					// A marker (kernel-app stage 3): it names the thread, its record the thread's opening.
					if "kernel/thread/"+f.Record.String() != f.Name {
						t.Fatalf("%s at (%d, %d): not a marker of its thread (%s)", f.Name, f.Tick, f.I, f.Record)
					}
					continue
				}
				th, _ := readMap(t, v, f.Record)["thread"].(cid.Cid)
				if !f.Record.Equals(st.Record) || "kernel/thread/"+th.String() != f.Name {
					t.Fatalf("%s at (%d, %d): not its step's record (%s)", f.Name, f.Tick, f.I, st.Record)
				}
			}
		}
	})
}

// stepsIn: the threads' steps (`kernel/thread/<thread>` at place 0: isStep) among fs, in order.
func stepsIn(fs []store.Fact) []store.Fact {
	var out []store.Fact
	for _, f := range fs {
		if strings.HasPrefix(f.Name, "kernel/thread/") && isStep(f) {
			out = append(out, f)
		}
	}
	return out
}

// record: the record of h's fact f, read from the store.
func (r *recorder) record(t testing.TB, h string, f store.Fact) map[string]any {
	t.Helper()
	v, err := r.st.View(h)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	return readMap(t, v, f.Record)
}

// kernelOf: the kernel's part a settled step links (its in, method, end, vars, …: plan-ka-stage3 B.3).
func (r *recorder) kernelOf(t testing.TB, h string, settled map[string]any) map[string]any {
	t.Helper()
	k, isCID := settled["kernel"].(cid.Cid)
	if !isCID {
		t.Fatalf("not a settled step: %v", settled)
	}
	return r.record(t, h, store.Fact{Name: "kernel", Record: k})
}

// threadOfFact: the thread a `kernel/thread/<T>` fact names, by its name (a fact's version, tick ‖
// i, names no thread: kernel-zig/src/index.zig events).
func threadOfFact(f store.Fact) cid.Cid {
	c, err := cid.Decode(strings.TrimPrefix(f.Name, "kernel/thread/"))
	if err != nil || !strings.HasPrefix(f.Name, "kernel/thread/") {
		return cid.Undef
	}
	return c
}

// isStep: whether a `kernel/thread/` fact is a step of its thread (place 0 of its version: tick ‖ i);
// one at a place > 0 is a marker naming the thread (kernel-app stage 3).
func isStep(f store.Fact) bool {
	return len(f.Version) == 16 && binary.BigEndian.Uint64(f.Version[8:]) == 1<<63
}

// factOf: the latest step of `thread` among fs (its name names it, at place 0: a marker naming it,
// at a place > 0, is not its step), and how many.
func factOf(fs []store.Fact, thread cid.Cid) (store.Fact, int) {
	var got store.Fact
	n := 0
	for _, f := range fs {
		if f.Name == "kernel/thread/"+thread.String() && isStep(f) {
			got = f
			n++
		}
	}
	return got, n
}

// newPool: a Pool closed at the end of the test; the store's report to a recorder.
func newPool(t testing.TB, e *kernel.Engine, s store.Engine, c Config) (*Pool, *recorder) {
	t.Helper()
	rec := &recorder{st: s}
	s.OnSave(rec.report)
	c.Engine, c.Store = e, s
	p, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	recorders.Store(p, rec)
	t.Cleanup(func() { p.Close(); recorders.Delete(p) })
	return p, rec
}

// recorders: each test pool's recorder (newPool), for runDue.
var recorders sync.Map

// runDue: the host's due service, as a test drives it (kernel-app stage 3): each `kernel/thread/<T>`
// fact of h reported since the last runDue, in the order saved, one Pool.Due for T each, until no
// new one is reported. An error: the first due call that failed (the rest are not made).
func runDue(p *Pool, h string) error {
	v, _ := recorders.Load(p)
	r := v.(*recorder)
	for {
		fs := r.of(h)
		r.mu.Lock()
		if r.told == nil {
			r.told = map[string]int{}
		}
		from := r.told[h]
		r.told[h] = len(fs)
		r.mu.Unlock()
		if from >= len(fs) {
			return nil
		}
		for _, f := range fs[from:] {
			th, ok := strings.CutPrefix(f.Name, "kernel/thread/")
			if !ok {
				continue
			}
			c, err := cid.Decode(th)
			if err != nil {
				return err
			}
			if _, err := p.Due(context.Background(), h, c, time.Now()); err != nil {
				r.mu.Lock()
				r.told[h] = from // told again by the next runDue
				r.mu.Unlock()
				return err
			}
		}
	}
}

// answered: the answer of the thread c opened, once the due service has run what is due (runDue:
// its handler's step, a job of its own).
func answered(t testing.TB, p *Pool, h string, c Entered) map[string]any {
	t.Helper()
	if err := runDue(p, h); err != nil { // the due service's calls first, each its own job
		t.Fatal(err)
	}
	if !c.Thread.Defined() {
		t.Fatalf("no thread: %+v", c)
	}
	a, _ := answerOf(t, p, h, c.Thread)["answer"].(map[string]any)
	return a
}

// answerOf: {answer?} of thread on a view of h — its newest step (store.ThreadStep) ended with the
// client's answer: that answer (the record `client` links), decoded; else {}.
func answerOf(t testing.TB, p *Pool, h string, thread cid.Cid) map[string]any {
	t.Helper()
	out := map[string]any{}
	onView(t, p, h, func(v store.View) {
		st, found, err := store.ThreadStep(v, thread)
		if err != nil {
			t.Fatal(err)
		}
		if found && st.Ended && st.Client.Defined() {
			out["answer"] = readMap(t, v, st.Client)
		}
	})
	return out
}

// endedOn: whether thread's newest step on a view of h ended it.
func endedOn(t testing.TB, p *Pool, h string, thread cid.Cid) bool {
	t.Helper()
	var ended bool
	onView(t, p, h, func(v store.View) {
		st, found, err := store.ThreadStep(v, thread)
		if err != nil {
			t.Fatal(err)
		}
		ended = found && st.Ended
	})
	return ended
}

func readFile(t testing.TB, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rawCID(b []byte) cid.Cid {
	h, _ := mh.Sum(b, mh.SHA2_256, -1)
	return cid.NewCidV1(cid.Raw, h)
}

func asMap(t testing.TB, v any) map[string]any {
	t.Helper()
	m, isMap := v.(map[string]any)
	if !isMap {
		t.Fatalf("not a map: %#v", v)
	}
	return m
}

// ------------------------------------------------------------------ the test instance

// The rows every test instance has (kernel-zig/test/call/next.wasm as the app "next"; probe.wasm
// as the app "probe", its `echo` reached by reference "probe.echo").
var rows = []any{
	map[string]any{"kind": "request", "path": "/kernel/head", "role": "root", "handler": "kernel.head"},
	map[string]any{"kind": "request", "path": "/c", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "read", "path": "/r", "role": "anyone", "handler": "next.main.read"},
}

// progs: the program records' CIDs (the same in every instance: same content), read from the
// installed app records (kernel/head/<app>/app → the app record → its programs).
type progs struct{ next cid.Cid }

// makeInstance: instance h made through the pool by its {image} arrival (imagetest: the system
// tree's rows, the apps next and probe).
func makeInstance(t testing.TB, p *Pool, h string) progs {
	t.Helper()
	return makeInstanceWith(t, p, h, rows)
}

// makeInstanceWith: makeInstance with the route table rows.
func makeInstanceWith(t testing.TB, p *Pool, h string, rows []any) progs {
	t.Helper()
	next := readFile(t, "kernel-zig/test/call/next.wasm")
	probe := readFile(t, "kernel-zig/test/call/probe.wasm")
	makeImage(t, p, h, imagetest.Spec{Rows: rows, Apps: []imagetest.App{imagetest.Next(next), imagetest.Probe(probe)}, Identity: identity, Handle: h})
	var ps progs
	onView(t, p, h, func(v store.View) {
		ps.next = programOf(t, v, "next", "main")
	})
	return ps
}

// makeImage: the instance spec makes, through Pool.Image (its first step written), or the test fails.
func makeImage(t testing.TB, p *Pool, h string, spec imagetest.Spec) {
	t.Helper()
	b := imagetest.MustBuild(t, spec)
	out, err := p.Image(context.Background(), h, b.Kernel, b.Given, b.Input, time.Unix(1, 0))
	if err != nil || !out.Wrote {
		t.Fatalf("the image of %s: %+v %s %v", h, out, bodyOf(out.Response), err)
	}
}

// programOf: the program record of app's role, read from its installed app record.
func programOf(t testing.TB, s store.Store, app, role string) cid.Cid {
	t.Helper()
	rec := readMap(t, s, latestOn(t, s, "kernel/head/"+app+"/app").Record)
	c, isCID := asMap(t, rec["programs"])[role].(cid.Cid)
	if !isCID {
		t.Fatalf("the app record of %s names no program %s: %v", app, role, rec)
	}
	return c
}

// arrival: an arrival as Pool.Enter takes it, and the host's clock for it.
type arrival struct {
	a  map[string]any
	at time.Time
}

// in: the arrival as skein_enter takes it (frame).
func (x arrival) in(t testing.TB) []byte {
	t.Helper()
	b, err := frame(x.a, x.at)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

var clock atomic.Int64

// tick: a time that moves forward.
func tick() time.Time {
	n := clock.Add(1)
	return time.Unix(int64(1764547200)+n/1000000, (n%1000000)*1000)
}

// requestOf: the {request: {record}} arrival of a request record.
func requestOf(rec map[string]any) arrival {
	return arrival{map[string]any{"request": map[string]any{"record": rec}}, tick()}
}

// request: a request arrival for path (unsigned; a time that moves forward).
func request(path string, body []byte) arrival {
	return requestOf(map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": path, "query": "", "headers": map[string]any{}, "body": body}})
}

// committed: whether an arrival came to a thread (written, or there already), not a response.
func committed(c Entered) bool { return c.Thread.Defined() && c.Response == nil }

// threadOf: the thread a committed request opened.
func threadOf(c Entered) cid.Cid { return c.Thread }

// pend: a request's view pass (its arrival and the pass's answer: a step built), to be committed.
type pend struct {
	x arrival
	e kernel.Entered
}

// in: its job's body on w (commitIn).
func (x pend) in(w *Writer) (Entered, error) { return commitIn(w, x.x, x.e) }

// bodies: what makes each request of passOf its own (kernel-app stage 1: the same request twice is
// one thread; passOf's callers each send another request).
var bodies atomic.Int64

// passOn: the view pass of x on h (Pool.Enter's first half: one call over a view); its answer.
func passOn(t testing.TB, p *Pool, h string, x arrival) kernel.Entered {
	t.Helper()
	e, err := p.pass(context.Background(), h, x.in(t))
	if err != nil {
		t.Fatal(err)
	}
	return e
}

// passWithStep: the view pass of x on h, which built a step (to be written), or the test fails.
func passWithStep(t testing.TB, p *Pool, h string, x arrival) kernel.Entered {
	t.Helper()
	e := passOn(t, p, h, x)
	if e.Step == nil {
		t.Fatalf("the pass built no step: %+v", e.Out)
	}
	return e
}

// passOf: the view pass on h of a request of its own (its body a fresh number), pending.
func passOf(t testing.TB, p *Pool, h, path string) pend {
	t.Helper()
	x := request(path, []byte(fmt.Sprint(bodies.Add(1))))
	return pend{x, passWithStep(t, p, h, x)}
}

// commitIn: Pool.Enter's job for a view pass e of x, on w (pool.go Enter): its write (Writer.Commit);
// refused because a read it made changed: the call again on the writer, the same arrival and time.
func commitIn(w *Writer, x arrival, e kernel.Entered) (Entered, error) {
	err := w.Commit(e)
	if err == nil {
		return Entered{Thread: e.Thread, Response: e.Response, Wrote: e.Step != nil}, nil
	}
	if !errors.Is(err, store.ErrRefused) {
		return Entered{}, err
	}
	w.p.reruns.Add(1)
	in, err := frame(x.a, x.at)
	if err != nil {
		return Entered{}, err
	}
	out, err := w.run(in, nil, MaxReruns-1)
	out.Reruns++
	return out, err
}

// commitOn: the job of a view pass e of x, on h's queue (commitIn).
func commitOn(t testing.TB, p *Pool, h string, x arrival, e kernel.Entered) (Entered, error) {
	t.Helper()
	var out Entered
	err := p.Job(context.Background(), h, func(w *Writer) (err error) {
		out, err = commitIn(w, x, e)
		return err
	})
	return out, err
}

// enter: Pool.Enter of x on h.
func enter(t testing.TB, p *Pool, h string, x arrival) (Entered, error) {
	t.Helper()
	return p.Enter(context.Background(), h, x.a, x.at)
}

// recorded: tx submitted to h (/txstatus/submit) and written: the instance holds it (its
// chain/tx/<txid>), so a later BEEF carrying it states nothing for it.
func recorded(t testing.TB, p *Pool, h string, tx *transaction.Transaction) {
	t.Helper()
	out, err := enter(t, p, h, request("/txstatus/submit", chaintest.BEEF(t, tx)))
	if err != nil || !committed(out) {
		t.Fatalf("not committed: %+v %v %s", out, err, bodyOf(out.Response))
	}
	if err := runDue(p, h); err != nil {
		t.Fatal(err)
	}
}

// commit: the front's flow — Pool.Enter of a request of its own (its view pass, then its job), then
// the due service's calls (runDue).
func commit(t testing.TB, p *Pool, h, path string) Entered {
	t.Helper()
	out, err := enter(t, p, h, request(path, []byte(fmt.Sprint(bodies.Add(1)))))
	if err != nil {
		t.Fatal(err)
	}
	if !committed(out) {
		t.Fatalf("not committed: %+v %s", out, bodyOf(out.Response))
	}
	if err := runDue(p, h); err != nil { // the due service's calls, each its own job
		t.Fatal(err)
	}
	return out
}

// bodyOf: a response's body as text, for messages.
func bodyOf(r *kernel.Response) string {
	if r == nil {
		return ""
	}
	return fmt.Sprintf("%d %s", r.Status, r.Body)
}

// logLenOf: the arrivals admitted (kernel-app stage 4: the steps that admit one, `kernel.commit`,
// and the first, `kernel.genesis`), read on s.
func logLenOf(t testing.TB, s store.Store) int64 {
	t.Helper()
	var n int64
	for _, f := range versionsOf(t, s, store.StepFact) {
		switch kernelPartOf(t, s, readMap(t, s, f.Record))["method"] {
		case "kernel.commit", "kernel.genesis":
			n++
		}
	}
	return n
}

// processedOf: the arrivals processed (stage S2: their count, less one while the latest
// kernel/step — the newest admitting step — ends "continue now": its processing is due).
func processedOf(t testing.TB, s store.Store) int64 {
	t.Helper()
	n := logLenOf(t, s)
	if f, found, err := store.Latest(s, store.StepFact); err != nil {
		t.Fatal(err)
	} else if found {
		end, _ := kernelPartOf(t, s, readMap(t, s, f.Record))["end"].(map[string]any)
		if cont, isCont := end["continue"].(map[string]any); isCont {
			w, _ := cont["wait"].([]any)
			if _, door := cont["from"]; len(w) == 0 && !door {
				n--
			}
		}
	}
	return n
}

// processed: processedOf on a view of h.
func processed(t testing.TB, p *Pool, h string) int64 {
	t.Helper()
	var n int64
	onView(t, p, h, func(v store.View) { n = processedOf(t, v) })
	return n
}

// logLen: the arrivals admitted (logLenOf on a view of h).
func logLen(t testing.TB, p *Pool, h string) int64 {
	t.Helper()
	var n int64
	onView(t, p, h, func(v store.View) { n = logLenOf(t, v) })
	return n
}

// dump: the set's index keys as text, read through a writer of the store (committed).
func dump(t testing.TB, s store.Engine, set string) string {
	t.Helper()
	w, err := s.Writer(set)
	if err != nil {
		t.Fatal(err)
	}
	ks, err := w.Keys(nil, nil, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, kv := range ks {
		fmt.Fprintf(&b, "%x = %x\n", kv.Key, kv.Value)
	}
	return b.String()
}

func eventually(t testing.TB, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("never: %s", what)
}

// waiting: how many jobs wait in h's queue (-1: no queue).
func (p *Pool) waiting(h string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queues[h]
	if q == nil {
		return -1
	}
	return len(q.waiting)
}

// ------------------------------------------------------------------ a store that fails on demand

// faulty wraps a store.Engine: hooks on a set's commits and on its reads.
type faulty struct {
	store.Engine
	mu sync.Mutex
	// onSave: called before a Commit of a batch of set; a non-nil error is that Commit's answer
	// (nothing written).
	onSave func(set string) error
	// onGet: called before every Get of a store id of set.
	onGet func(set string) error
}

func (f *faulty) hooks() (func(string) error, func(string) error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.onSave, f.onGet
}

func (f *faulty) set(save, get func(string) error) {
	f.mu.Lock()
	f.onSave, f.onGet = save, get
	f.mu.Unlock()
}

func (f *faulty) Writer(set string) (store.Writer, error) {
	w, err := f.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &faultyStore{Writer: w, f: f, set: set}, nil
}

func (f *faulty) View(set string) (store.View, error) {
	v, err := f.Engine.View(set)
	if err != nil {
		return nil, err
	}
	return &faultyView{View: v, f: f, set: set}, nil
}

type faultyStore struct {
	store.Writer
	f      *faulty
	set    string
	moving bool
}

// Begin: every batch is a write (it settles a step) — each is counted at its commit.
func (s *faultyStore) Begin() error { s.moving = true; return s.Writer.Begin() }

func (s *faultyStore) Commit() error {
	if s.moving {
		s.moving = false
		if save, _ := s.f.hooks(); save != nil {
			if err := save(s.set); err != nil {
				s.Writer.Rollback()
				return err
			}
		}
	}
	return s.Writer.Commit()
}

func (s *faultyStore) Get(c []byte) ([]byte, bool, error) {
	if _, get := s.f.hooks(); get != nil {
		if err := get(s.set); err != nil {
			return nil, false, err
		}
	}
	return s.Writer.Get(c)
}

type faultyView struct {
	store.View
	f   *faulty
	set string
}

func (v *faultyView) Get(c []byte) ([]byte, bool, error) {
	if _, get := v.f.hooks(); get != nil {
		if err := get(v.set); err != nil {
			return nil, false, err
		}
	}
	return v.View.Get(c)
}

// failNth: a save hook failing the n-th save (1 = the next) of set with err, then passing; times:
// how many in a row fail from there (0: all).
func failNth(set string, n, times int, err error) func(string) error {
	var mu sync.Mutex
	seen, failed := 0, 0
	return func(s string) error {
		if s != set {
			return nil
		}
		mu.Lock()
		defer mu.Unlock()
		seen++
		if seen < n || (times > 0 && failed >= times) {
			return nil
		}
		failed++
		return err
	}
}

var errDisk = errors.New("disk on fire")

// refusalOf: the refusal a response carries — the kernel's JSON body
// {"status":"error","code","description"} (D-11) — as {status, code?, reason}; nil: none.
func refusalOf(r *kernel.Response) map[string]any {
	if r == nil {
		return nil
	}
	var b struct{ Status, Code, Description string }
	if json.Unmarshal(r.Body, &b) != nil || b.Status != "error" {
		return nil
	}
	out := map[string]any{"status": r.Status, "reason": b.Description}
	if b.Code != "" {
		out["code"] = b.Code
	}
	return out
}

// refusedOf: the refusal an arrival came to (refusalOf its response), or nil.
func refusedOf(c Entered) map[string]any { return refusalOf(c.Response) }
