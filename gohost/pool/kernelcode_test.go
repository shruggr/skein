package pool

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

// plan-ka-kernelcode 6.3 (Go, tests 1, 3-7, 9): an instance runs the kernel its `kernel/code` names.
//
// WHICH KERNEL RAN A CALL: every Engine here is made on a traced runtime (a test-only engine.Runtime
// wrapper): each module it compiles is known by the SHA-256 of its bytes, and each `skein_enter` call
// (one per kernel call: kernel.Kernel.Enter) is recorded with the SHA-256 of the module its instance
// was made from. A call ran K when its `skein_enter` entries are sha256(K).

// ------------------------------------------------------------------ the traced runtime

type sum = [32]byte

// traced: an engine.Runtime that counts each module compiled (by sha256 of its bytes) and records,
// in order, the module of every `skein_enter` call.
type traced struct {
	engine.Runtime
	mu       sync.Mutex
	compiles map[sum]int
	enters   []sum
}

func newTraced(rt engine.Runtime) *traced { return &traced{Runtime: rt, compiles: map[sum]int{}} }

func (r *traced) Compile(b []byte) (engine.Module, error) {
	m, err := r.Runtime.Compile(b)
	if err != nil {
		return nil, err
	}
	s := sha256.Sum256(b)
	r.mu.Lock()
	r.compiles[s]++
	r.mu.Unlock()
	return &tracedModule{Module: m, sha: s, r: r}, nil
}

// mark: how many `skein_enter` calls were recorded so far.
func (r *traced) mark() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.enters)
}

// between: the modules of the `skein_enter` calls recorded in [from, to) (to < 0: up to now).
func (r *traced) between(from, to int) []sum {
	r.mu.Lock()
	defer r.mu.Unlock()
	if to < 0 {
		to = len(r.enters)
	}
	return append([]sum(nil), r.enters[from:to]...)
}

// compiled: how often the module with these bytes was compiled; total: all compiles.
func (r *traced) compiled(b []byte) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.compiles[sha256.Sum256(b)]
}

func (r *traced) total() (n int, each map[sum]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	each = map[sum]int{}
	for s, c := range r.compiles {
		n += c
		each[s] = c
	}
	return n, each
}

type tracedModule struct {
	engine.Module
	sha sum
	r   *traced
}

func (m *tracedModule) Instantiate(h engine.Hosts, data any) (engine.Instance, error) {
	i, err := m.Module.Instantiate(h, data)
	if err != nil {
		return nil, err
	}
	return &tracedInstance{Instance: i, m: m}, nil
}

type tracedInstance struct {
	engine.Instance
	m *tracedModule
}

func (i *tracedInstance) Call(name string, args ...uint64) ([]uint64, error) {
	if name == "skein_enter" {
		i.m.r.mu.Lock()
		i.m.r.enters = append(i.m.r.enters, i.m.sha)
		i.m.r.mu.Unlock()
	}
	return i.Instance.Call(name, args...)
}

// One traced Engine per backend for these tests (kernels compiled once per code per Engine).
var (
	tracedOnce  sync.Once
	tracedEngs  []*kernel.Engine
	tracedRts   []*traced
	tracedNames []string
	tracedErr   error
)

// eachTraced: f on every backend's traced Engine.
func eachTraced(t *testing.T, f func(t *testing.T, e *kernel.Engine, tr *traced)) {
	tracedOnce.Do(func() {
		for _, b := range enginetest.Backends() {
			tr := newTraced(b.New())
			e, err := kernel.NewEngine(tr, fuelwasm.Bytes())
			if err != nil {
				tracedErr = fmt.Errorf("%s: %w", b.Name, err)
				return
			}
			tracedEngs, tracedRts, tracedNames = append(tracedEngs, e), append(tracedRts, tr), append(tracedNames, b.Name)
		}
	})
	if tracedErr != nil {
		t.Fatal(tracedErr)
	}
	for i, e := range tracedEngs {
		t.Run(tracedNames[i], func(t *testing.T) { f(t, e, tracedRts[i]) })
	}
}

// ------------------------------------------------------------------ the kernels

// kernelK: the shipped kernel. kernelK2 (K'): the shipped kernel with one wasm custom section
// appended — another code ID, the same imports and behaviour.
func kernelK() []byte { return kernelwasm.Bytes() }

var kernelK2 = sync.OnceValue(func() []byte { return withCustom(kernelwasm.Bytes(), "skein-test", []byte("K'")) })

// withCustom: b with a custom section (id 0, its size, the name's length and the name, payload)
// appended.
func withCustom(b []byte, name string, payload []byte) []byte {
	body := append(uleb(uint64(len(name))), name...)
	body = append(body, payload...)
	out := append([]byte(nil), b...)
	out = append(out, 0)
	out = append(out, uleb(uint64(len(body)))...)
	return append(out, body...)
}

func uleb(x uint64) []byte {
	var out []byte
	for {
		c := byte(x & 0x7f)
		x >>= 7
		if x != 0 {
			out = append(out, c|0x80)
			continue
		}
		return append(out, c)
	}
}

// ran: the trace's entries all ran the kernel with these bytes, and there is at least one.
func ran(t testing.TB, what string, got []sum, k []byte) {
	t.Helper()
	if len(got) == 0 {
		t.Fatalf("%s: no kernel call", what)
	}
	want := sha256.Sum256(k)
	for i, s := range got {
		if s != want {
			t.Fatalf("%s: call %d of %d ran the kernel %x, want %x", what, i+1, len(got), s[:6], want[:6])
		}
	}
}

// ------------------------------------------------------------------ the instance and root's install

// kcRows: guardRows and root's `objects` op (as images/default's etc/routes.json has it).
var kcRows = append(append([]any{}, guardRows...),
	map[string]any{"kind": "request", "path": "/kernel/objects", "role": "root", "handler": "kernel.objects"},
)

// claimedKC: instance h of kcRows (the shipped kernel), claimed by root (its first request).
func claimedKC(t testing.TB, p *Pool, h string) *ec.PrivateKey {
	t.Helper()
	makeInstanceWith(t, p, h, kcRows)
	root := newKey(t)
	if c := commitSigned(t, p, h, signedReq(t, root, "/claim", nil)); !committed(c) {
		t.Fatalf("the claim: %+v %s", c, bodyOf(c.Response))
	}
	return root
}

func dagCID(t testing.TB, b []byte) cid.Cid {
	t.Helper()
	c, err := (cid.V1Builder{Codec: cid.DagCBOR, MhType: mh.SHA2_256}).Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// installOf: root's install of mod as the app name's one program (named as the app: the kernel's, plan
// 2.5; the app `updated`'s) on h, as two signed requests: `/kernel/objects` with the code block, its
// program record and its app record (the instance's own records of the app with the code changed; the
// app record names no tree), then `/kernel/head {name: "<name>/app", tree: <the app record>}`. The records are read on a view of h through p.
func installOf(t testing.TB, p *Pool, h string, root *ec.PrivateKey, name string, mod []byte) (objects, head arrival) {
	t.Helper()
	var prog, app map[string]any
	onView(t, p, h, func(v store.View) {
		app = readMap(t, v, latestOn(t, v, "kernel/head/"+name+"/app").Record)
		prog = readMap(t, v, programOf(t, v, name, name))
	})
	code := map[string]any{}
	for k, x := range asMap(t, prog["code"]) {
		code[k] = x
	}
	code["wasm"] = rawCID(mod)
	prog["code"] = code
	pb := dagcbor.MustEncode(prog)
	pc := dagCID(t, pb)
	app["programs"] = map[string]any{name: pc}
	delete(app, "tree")
	ab := dagcbor.MustEncode(app)
	ac := dagCID(t, ab)
	body := dagcbor.MustEncode(map[string]any{"records": []any{
		map[string]any{"cid": rawCID(mod), "bytes": mod},
		map[string]any{"cid": pc, "bytes": pb},
		map[string]any{"cid": ac, "bytes": ab},
	}})
	return signedReq(t, root, "/kernel/objects", body), signedReq(t, root, "/kernel/head", dagcbor.MustEncode(map[string]any{"name": name + "/app", "tree": ac}))
}

// landOn: x entered on h through p (its view pass and job), then its thread's one due call (its
// handler's step: the kernel op) — no other due call is made — which steps and ends the thread.
func landOn(t testing.TB, p *Pool, h string, x arrival) (Entered, DueOut) {
	t.Helper()
	c, err := enter(t, p, h, x)
	if err != nil || !committed(c) || !c.Wrote {
		t.Fatalf("%+v %s %v", c, bodyOf(c.Response), err)
	}
	d, err := p.Due(context.Background(), h, c.Thread, tick())
	if err != nil || !d.Stepped {
		t.Fatalf("the handler's due call: %+v %v", d, err)
	}
	if !endedOn(t, p, h, c.Thread) {
		t.Fatalf("the op's thread %s did not end", c.Thread)
	}
	return c, d
}

// kernelCodeIs: the newest `kernel/code` on a view of h names mod, and that fact.
func kernelCodeIs(t testing.TB, p *Pool, h string, mod []byte) store.FactAt {
	t.Helper()
	var f store.FactAt
	onView(t, p, h, func(v store.View) {
		f = latestOn(t, v, CodeFact)
		if c, _ := readMap(t, v, f.Record)["code"].(cid.Cid); !c.Equals(rawCID(mod)) {
			t.Fatalf("kernel/code names %s, want %s", c, rawCID(mod))
		}
	})
	return f
}

// ------------------------------------------------------------------ 1

// 6.3 1: the first call runs the kernel the image names. An image whose etc/kernel.wasm is K': the
// {image} call ran K' (Pool.Image is handed the image's kernel); the first step states
// kernel/head/kernel/app (its record's programs.kernel → a program whose code.wasm is K') and then
// kernel/code → {code: RawCID(K')}; the block of K' is in the set; the next call runs K' (read from the
// instance's kernel/code).
func TestKernelFromImage(t *testing.T) {
	eachTraced(t, func(t *testing.T, e *kernel.Engine, tr *traced) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			k2 := kernelK2()
			m := tr.mark()
			makeImage(t, p, "a", imagetest.Spec{Rows: rows, Apps: []imagetest.App{imagetest.Next(readFile(t, "kernel-zig/test/call/next.wasm"))}, Identity: identity, Handle: "a", Kernel: k2})
			ran(t, "the {image} call", tr.between(m, -1), k2)
			onView(t, p, "a", func(v store.View) {
				head := versionsOf(t, v, "kernel/head/kernel/app")
				code := versionsOf(t, v, CodeFact)
				if len(head) != 1 || len(code) != 1 || head[0].Tick != 1 || code[0].Tick != 1 || code[0].I != head[0].I+1 {
					t.Fatalf("the first step's kernel facts: head %+v, code %+v", head, code)
				}
				prog := readMap(t, v, programOf(t, v, "kernel", "kernel"))
				if w, _ := asMap(t, prog["code"])["wasm"].(cid.Cid); !w.Equals(rawCID(k2)) {
					t.Fatalf("the kernel app's program: %v", prog)
				}
				if c, _ := readMap(t, v, code[0].Record)["code"].(cid.Cid); !c.Equals(rawCID(k2)) {
					t.Fatalf("kernel/code: %v", readMap(t, v, code[0].Record))
				}
				b, ok, err := v.Get(rawCID(k2).Bytes())
				if err != nil || !ok || string(b) != string(k2) {
					t.Fatalf("K''s block in the set: %v %v", ok, err)
				}
			})
			m = tr.mark()
			commit(t, p, "a", "/c")
			ran(t, "the next call", tr.between(m, -1), k2)
		})
	})
}

// ------------------------------------------------------------------ 3

// 6.3 3: two instances, two kernels. `a` from an image with K (the shipped kernel), `b` with K';
// interleaved calls (a, b, a, b; each the front's flow: view pass, job, due calls): every `a` call
// ran K, every `b` call ran K'. A program both run (the app `next`) is compiled once: on a fresh
// traced Engine, the compiles counted by module bytes are each 1, and b's calls — after a's first
// call compiled `next` — compile nothing more.
func TestTwoInstancesTwoKernels(t *testing.T) {
	for _, bk := range enginetest.Backends() {
		t.Run(bk.Name, func(t *testing.T) {
			eachStore(t, func(t *testing.T, s store.Engine) {
				tr := newTraced(bk.New())
				e, err := kernel.NewEngine(tr, fuelwasm.Bytes())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { e.Close() }) // after the pool's Close (cleanups run last first)
				p, _ := newPool(t, e, s, Config{})
				k1, k2 := kernelK(), kernelK2()
				next := readFile(t, "kernel-zig/test/call/next.wasm")
				spec := func(h string, k []byte) imagetest.Spec {
					return imagetest.Spec{Rows: rows, Apps: []imagetest.App{imagetest.Next(next)}, Identity: identity, Handle: h, Kernel: k}
				}
				makeImage(t, p, "a", spec("a", nil))
				makeImage(t, p, "b", spec("b", k2))
				afterImages, _ := tr.total()
				var afterFirst int
				for i, h := range []string{"a", "b", "a", "b"} {
					m := tr.mark()
					commit(t, p, h, "/c")
					k := k1
					if h == "b" {
						k = k2
					}
					ran(t, fmt.Sprintf("call %d on %s", i+1, h), tr.between(m, -1), k)
					if i == 0 {
						afterFirst, _ = tr.total()
					}
				}
				n, each := tr.total()
				if tr.compiled(k1) != 1 || tr.compiled(k2) != 1 {
					t.Fatalf("K compiled %d times, K' %d", tr.compiled(k1), tr.compiled(k2))
				}
				for s, c := range each {
					if c != 1 {
						t.Fatalf("the module %x compiled %d times", s[:6], c)
					}
				}
				if afterFirst <= afterImages || n != afterFirst {
					t.Fatalf("compiles: %d after the images, %d after a's first call, %d after b's calls: want b's calls to compile nothing", afterImages, afterFirst, n)
				}
			})
		})
	}
}

// ------------------------------------------------------------------ 4

// 6.3 4: a kernel change mid-call refuses that call; the rerun runs the new code, through a real
// install. TWO WRITERS SHARING NO QUEUE: pools p1 and p2 over one store (secondPool). `a` claimed by
// root (its key). THE INTERLEAVING (fixed): X = an unsigned /c request entered on p1: its view pass
// reads kernel/code (K) and runs K; inside its job's write — its reads held, not landed (watched's
// before hook) — root's install lands whole on p2: `/kernel/objects` (the block of K', program record, app
// record) and its handler step, then `/kernel/head {name: "kernel/app", tree}` and its handler step,
// both run by K. Then X's write goes on: refused (its read of kernel/code changed); its rerun, on p1's
// writer, reads kernel/code again and runs K'; its step lands once (Reruns 1). Every later call runs
// K'.
func TestKernelChangedUnderACall(t *testing.T) {
	eachTraced(t, func(t *testing.T, e *kernel.Engine, tr *traced) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			ws := &watched{Engine: s}
			p1, rec := newPool(t, e, ws, Config{})
			p2 := secondPool(t, p1)
			root := claimedKC(t, p1, "a")
			k1, k2 := kernelK(), kernelK2()
			kernelCodeIs(t, p1, "a", k1)
			objects, head := installOf(t, p1, "a", root, "kernel", k2)
			x := request("/c", []byte("under the install"))
			m := tr.mark()
			var hookFrom, hookTo int
			fired := false
			ws.setBefore(func(set string) {
				if set != "a" || fired {
					return
				}
				fired = true
				hookFrom = tr.mark()
				landOn(t, p2, "a", objects)
				landOn(t, p2, "a", head)
				hookTo = tr.mark()
			})
			from := ws.count()
			c, err := enter(t, p1, "a", x)
			ws.setBefore(nil)
			if err != nil || !fired {
				t.Fatalf("%v (the install fired: %v)", err, fired)
			}
			if !committed(c) || !c.Wrote || c.Reruns != 1 {
				t.Fatalf("X: %+v %s, want written after one rerun", c, bodyOf(c.Response))
			}
			ran(t, "X's view pass", tr.between(m, hookFrom), k1)
			ran(t, "the install (the old kernel runs it)", tr.between(hookFrom, hookTo), k1)
			ran(t, "X's rerun", tr.between(hookTo, -1), k2)
			var refused []seen
			for _, sn := range ws.since(from) {
				if sn.err != nil {
					refused = append(refused, sn)
				}
			}
			if len(refused) != 1 {
				t.Fatalf("refused writes: %+v, want X's one", refused)
			}
			refusedOn(t, refused[0].err, CodeFact)
			if _, n := factOf(rec.of("a"), c.Thread); n != 1 {
				t.Fatalf("X's thread has %d steps, want its admitting step once", n)
			}
			kernelCodeIs(t, p1, "a", k2)
			m = tr.mark()
			if err := runDue(p1, "a"); err != nil { // X's handler step (and the install threads' facts: nothing due)
				t.Fatal(err)
			}
			commit(t, p1, "a", "/c")
			commit(t, p2, "a", "/c")
			ran(t, "every later call", tr.between(m, -1), k2)
			if a := answerOf(t, p1, "a", c.Thread)["answer"]; a == nil {
				t.Fatal("X's thread has no answer")
			}
			stepInvariant(t, p1, "a")
		})
	})
}

// ------------------------------------------------------------------ 5

// 6.3 5: the installing step is not refused by its own statement. Root's install on one pool: the
// `/kernel/objects` and `/kernel/head` arrivals are written with no rerun (Reruns 0), and their
// handler steps — the head's reads kernel/code (K) and states kernel/code (K') in the same write — land
// with no rerun (the pool's rerun count unchanged; the head's handler step is one kernel call, by K).
func TestKernelInstallNotRefusedByItself(t *testing.T) {
	eachTraced(t, func(t *testing.T, e *kernel.Engine, tr *traced) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			root := claimedKC(t, p, "a")
			k1, k2 := kernelK(), kernelK2()
			objects, head := installOf(t, p, "a", root, "kernel", k2)
			before := p.Stats().Reruns
			oc, _ := landOn(t, p, "a", objects)
			hc, err := enter(t, p, "a", head)
			if err != nil || !committed(hc) || !hc.Wrote {
				t.Fatalf("head: %+v %s %v", hc, bodyOf(hc.Response), err)
			}
			m := tr.mark()
			d, err := p.Due(context.Background(), "a", hc.Thread, tick())
			if err != nil || !d.Stepped {
				t.Fatalf("the head's handler step: %+v %v", d, err)
			}
			if got := tr.between(m, -1); len(got) != 1 {
				t.Fatalf("the head's handler step: %d kernel calls, want 1 (no rerun)", len(got))
			}
			ran(t, "the head's handler step", tr.between(m, -1), k1)
			if oc.Reruns != 0 || hc.Reruns != 0 || p.Stats().Reruns != before {
				t.Fatalf("reruns: objects %d, head %d, pool %d → %d", oc.Reruns, hc.Reruns, before, p.Stats().Reruns)
			}
			f := kernelCodeIs(t, p, "a", k2)
			if st := stepRow(t, p, "a", hc.Thread); st.Tick != f.Tick || !st.Ended {
				t.Fatalf("kernel/code at tick %d, the head's handler step %+v", f.Tick, st)
			}
		})
	})
}

// ------------------------------------------------------------------ 6

// 6.3 6: a kernel the host cannot run, installed by root (enginetest.EmptyModule: it imports env.x,
// not the kernel's table): the install lands (run by K); the next call on that instance fails before
// any kernel runs, naming the import; nothing is written (the set's keys unchanged); another instance
// still runs.
func TestKernelTheHostCannotRun(t *testing.T) {
	eachTraced(t, func(t *testing.T, e *kernel.Engine, tr *traced) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			root := claimedKC(t, p, "a")
			makeInstanceWith(t, p, "b", kcRows)
			bad := enginetest.EmptyModule()
			objects, head := installOf(t, p, "a", root, "kernel", bad)
			m := tr.mark()
			landOn(t, p, "a", objects)
			landOn(t, p, "a", head)
			ran(t, "the install", tr.between(m, -1), kernelK())
			kernelCodeIs(t, p, "a", bad)
			keys := dump(t, s, "a")
			m = tr.mark()
			_, err := enter(t, p, "a", request("/c", []byte("after")))
			if err == nil || !strings.Contains(err.Error(), "env.x") || !strings.Contains(err.Error(), "the kernel's imports are not this host's") {
				t.Fatalf("the next call: %v, want refused naming env.x", err)
			}
			if n := len(tr.between(m, -1)); n != 0 {
				t.Fatalf("%d kernel calls ran", n)
			}
			if dump(t, s, "a") != keys {
				t.Fatal("the failed call wrote to the set")
			}
			m = tr.mark()
			commit(t, p, "b", "/c")
			ran(t, "the other instance", tr.between(m, -1), kernelK())
		})
	})
}

// ------------------------------------------------------------------ 7

// 6.3 7 (plan 12): ErrNoKernel. An instance made by Pool.Image (the Maker bypassed) from an image with
// no etc/kernel.wasm (imagetest NoKernel), the {image} call run with the shipped kernel: it holds no
// kernel app and no kernel/code; the next call is pool.ErrNoKernel and writes nothing. Pool.Image
// handed no kernel is ErrNoKernel too.
func TestNoKernel(t *testing.T) {
	eachTraced(t, func(t *testing.T, e *kernel.Engine, tr *traced) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p, _ := newPool(t, e, s, Config{})
			b := imagetest.MustBuild(t, imagetest.Spec{Rows: rows, Apps: []imagetest.App{imagetest.Next(readFile(t, "kernel-zig/test/call/next.wasm"))}, Identity: identity, Handle: "n", NoKernel: true})
			if b.Kernel != nil {
				t.Fatal("NoKernel built a kernel")
			}
			if _, err := p.Image(context.Background(), "n", b.Kernel, b.Given, b.Input, tick()); !errors.Is(err, ErrNoKernel) {
				t.Fatalf("Image with no kernel: %v", err)
			}
			out, err := p.Image(context.Background(), "n", kernelK(), b.Given, b.Input, tick())
			if err != nil || !out.Wrote {
				t.Fatalf("the image: %+v %s %v", out, bodyOf(out.Response), err)
			}
			onView(t, p, "n", func(v store.View) {
				for _, name := range []string{"kernel/head/kernel/app", CodeFact} {
					if _, found, err := store.Latest(v, name); err != nil || found {
						t.Fatalf("%s: found %v %v", name, found, err)
					}
				}
			})
			keys := dump(t, s, "n")
			m := tr.mark()
			if _, err := enter(t, p, "n", request("/c", nil)); !errors.Is(err, ErrNoKernel) {
				t.Fatalf("the next call: %v, want ErrNoKernel", err)
			}
			if n := len(tr.between(m, -1)); n != 0 || dump(t, s, "n") != keys {
				t.Fatalf("%d kernel calls ran, or the set was written", n)
			}
		})
	})
}

// ------------------------------------------------------------------ 9

// 6.3 (brief 9): a kernel update with a thread in flight. TWO WRITERS SHARING NO QUEUE: pools p1 and
// p2 over one store. THE INTERLEAVING (fixed): a /c request T on `a` is entered on p1 and admitted by
// K (its admitting step written; its handler step not run: a due call owed); then root's install of
// K' lands whole on p2 (objects and head, each with its handler step, run by K); then T's due call is
// made on p1: it reads kernel/code (K') and its handler step runs on K' — the thread continues on the
// code named when its next step runs. The thread ends as it would have: its answer is the same as
// the same request's on `b` (made alike, no install, all on K).
func TestKernelUpdateThreadInFlight(t *testing.T) {
	eachTraced(t, func(t *testing.T, e *kernel.Engine, tr *traced) {
		eachStore(t, func(t *testing.T, s store.Engine) {
			p1, _ := newPool(t, e, s, Config{})
			p2 := secondPool(t, p1)
			root := claimedKC(t, p1, "a")
			claimedKC(t, p1, "b")
			k1, k2 := kernelK(), kernelK2()
			objects, head := installOf(t, p1, "a", root, "kernel", k2)
			body := []byte("in flight")

			m := tr.mark()
			c, err := enter(t, p1, "a", request("/c", body))
			if err != nil || !committed(c) || !c.Wrote {
				t.Fatalf("T's admission: %+v %v", c, err)
			}
			ran(t, "T's admission", tr.between(m, -1), k1)
			if endedOn(t, p1, "a", c.Thread) {
				t.Fatal("T ended at its admission: no handler step owed")
			}

			m = tr.mark()
			landOn(t, p2, "a", objects)
			landOn(t, p2, "a", head)
			ran(t, "the install", tr.between(m, -1), k1)
			kernelCodeIs(t, p1, "a", k2)

			m = tr.mark()
			d, err := p1.Due(context.Background(), "a", c.Thread, tick())
			if err != nil || !d.Stepped {
				t.Fatalf("T's due call: %+v %v", d, err)
			}
			ran(t, "T's handler step", tr.between(m, -1), k2)
			got := answerOf(t, p1, "a", c.Thread)["answer"]
			if got == nil {
				t.Fatal("T has no answer")
			}

			cb, err := enter(t, p1, "b", request("/c", body))
			if err != nil || !committed(cb) {
				t.Fatalf("on b: %+v %v", cb, err)
			}
			if _, err := p1.Due(context.Background(), "b", cb.Thread, tick()); err != nil {
				t.Fatal(err)
			}
			want := answerOf(t, p1, "b", cb.Thread)["answer"]
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("T's answer under K': %v, want as under K: %v", got, want)
			}
			stepInvariant(t, p1, "a")
		})
	})
}
