package due_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
)

const h = "ts"

// said: the fact the say request's handler states (txstatus: /txstatus/say emits <name> {value}).
const said = "txstatus/said/x"

// node: one process's host parts over a pebble home: the engine, the store, the chain service, the
// pool; the tool with the due service once started (start).
type node struct {
	t   *testing.T
	ctx context.Context
	s   store.Engine
	p   *pool.Pool
	du  *due.Runner
	tl  *tell.Tool
}

func newNode(t *testing.T, s store.Engine) *node {
	t.Helper()
	n := &node{t: t, ctx: context.Background(), s: s}
	eng, err := kernel.NewEngine(enginetest.Backends()[0].New(), fuelwasm.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	svc, err := chain.New(chain.Config{Store: s, Network: chain.Regtest, Runtime: eng.Runtime()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close() })
	if n.p, err = pool.New(pool.Config{Engine: eng, Store: s, Chain: svc}); err != nil {
		t.Fatal(err)
	}
	if err := svc.Start(n.ctx); err != nil {
		t.Fatal(err)
	}
	return n
}

// start: the tool with the durable due service, started (a host's start: told from its progress).
func (n *node) start() {
	n.t.Helper()
	n.du = due.New(n.p, slog.Default())
	var err error
	if n.tl, err = tell.New(tell.Config{Store: n.s}, n.du.Service()); err != nil {
		n.t.Fatal(err)
	}
	if err := n.tl.Start(); err != nil {
		n.t.Fatal(err)
	}
}

// caughtUp: the due service's progress at the store's Low (every save told and done).
func (n *node) caughtUp() {
	n.t.Helper()
	low := n.s.Low()
	for end := time.Now().Add(20 * time.Second); n.tl.Progress(due.Name) < low; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			n.t.Fatalf("the due service's progress %d below %d", n.tl.Progress(due.Name), low)
		}
	}
}

// close: the due service, the tool, the pool (a host's stop).
func (n *node) close() {
	if n.du != nil {
		n.du.Stop()
	}
	if n.tl != nil {
		n.tl.Close()
	}
	n.p.Close()
}

// say: the say request's arrival (body {name: said, value: 1}); its time is the call's.
func say() map[string]any {
	body := dagcbor.MustEncode(map[string]any{"name": said, "value": int64(1)})
	return map[string]any{"request": map[string]any{"record": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/txstatus/say", "query": "", "headers": map[string]any{}, "body": body}}}}
}

// sayAt: the say request's time (the old arrival's [1764547300, 0]).
var sayAt = time.Unix(1764547300, 0)

// txstatusImage: the txstatus fixture as instance handle — images/default with ../txstatus installed
// (images/default and fixture.Txstatus(), walked by files below) — as the {image} call's given side
// (every file's git blob and the input object, by CID bytes) and the input object's CID.
func txstatusImage(t testing.TB, handle string) (map[string][]byte, cid.Cid) {
	t.Helper()
	given := map[string][]byte{}
	blob := func(b []byte) cid.Cid {
		c, obj := imagetest.Blob(b)
		given[string(c.Bytes())] = obj
		return c
	}
	files := func(dir string) []any {
		var paths []string
		if err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() {
				if info.Name() == ".git" {
					return filepath.SkipDir
				}
				return nil
			}
			paths = append(paths, p)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		sort.Strings(paths)
		var out []any
		for _, p := range paths {
			info, _ := os.Stat(p)
			rel, _ := filepath.Rel(dir, p)
			mode := "100644"
			if info.Mode()&0o100 != 0 {
				mode = "100755"
			}
			b, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, map[string]any{"path": filepath.ToSlash(rel), "mode": mode, "blob": blob(b)})
		}
		return out
	}
	img := files(filepath.Join(fixture.Root(), "images", "default"))
	img = append(img, map[string]any{"path": "etc/apps.json", "mode": "100644", "blob": blob([]byte(`{"install": ["../txstatus"]}`))})
	img, _ = imagetest.WithKernel(given, img) // the shipped kernel, as the stock host adds it
	apps := map[string]any{"../txstatus": files(fixture.Txstatus())}
	b := dagcbor.MustEncode(map[string]any{"image": img, "apps": apps, "identity": fixture.Identity, "handle": handle})
	in, err := cid.Prefix{Version: 1, Codec: cid.DagCBOR, MhType: mh.SHA2_256, MhLength: -1}.Sum(b)
	if err != nil {
		t.Fatal(err)
	}
	given[string(in.Bytes())] = b
	return given, in
}

// facts: h's versions of the fact name, read from a store view.
func (n *node) facts(name string) []store.FactAt {
	n.t.Helper()
	return n.factsOn(h, name)
}

// factsOn: handle's versions of the fact name, read from a store view.
func (n *node) factsOn(handle, name string) []store.FactAt {
	n.t.Helper()
	var out []store.FactAt
	if err := n.p.View(n.ctx, handle, func(v store.View) error {
		fs, err := store.Under(v, name)
		for _, f := range fs {
			if f.Name == name {
				out = append(out, f)
			}
		}
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return out
}

// steps: the place-0 rows of kernel/thread/<thread> (its steps).
func (n *node) steps(thread cid.Cid) int {
	n.t.Helper()
	return n.stepsOn(h, thread)
}

// lastThread: the thread of h's newest settled step.
func (n *node) lastThread() cid.Cid {
	n.t.Helper()
	var th cid.Cid
	if err := n.p.View(n.ctx, h, func(v store.View) error {
		f, ok, err := store.Latest(v, store.StepFact)
		if err != nil || !ok {
			n.t.Fatalf("no settled step: %v", err)
		}
		st, err := store.ReadStep(v, f.Record)
		th = st.Thread
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return th
}

// ended: whether thread's newest step ended it (the old `answer` op's "finished").
func (n *node) ended(thread cid.Cid) bool {
	n.t.Helper()
	var ended bool
	if err := n.p.View(n.ctx, h, func(v store.View) error {
		st, ok, err := store.ThreadStep(v, thread)
		ended = ok && st.Ended
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return ended
}

// exitAt: a store whose writers of h exit the process (code 3) at the given commit of a batch, as a
// kill would stop it there; armed by arm.
type exitAt struct {
	store.Engine
	armed atomic.Bool
	n     atomic.Int32
	at    int32
}

func (e *exitAt) Writer(set string) (store.Store, error) {
	w, err := e.Engine.Writer(set)
	if err != nil || set != h {
		return w, err
	}
	return &exitWriter{Store: w, e: e}, nil
}

type exitWriter struct {
	store.Store
	e *exitAt
}

func (w *exitWriter) Commit() error {
	if w.e.armed.Load() && w.e.n.Add(1) == w.e.at {
		os.Exit(3)
	}
	return w.Store.Commit()
}

func (w *exitWriter) Step(st store.Step) error { return w.Store.(store.Conditional).Step(st) }

func (w *exitWriter) Hold(rs ...store.Range) error { return w.Store.(store.Conditional).Hold(rs...) }
func (w *exitWriter) Chain(p store.ChainPart) error {
	return w.Store.(store.Conditional).Chain(p)
}

// TestCrashChild is the child of TestCrashBetweenCommitAndHandler: it makes h and commits a say
// request, and exits the process at the job's second write — the handler's due call — as a kill
// would stop it between the commit step and the handler's step.
func TestCrashChild(t *testing.T) {
	dir := os.Getenv("DUE_CRASH_DIR")
	if dir == "" {
		t.Skip("run by TestCrashBetweenCommitAndHandler")
	}
	base, err := pebble.Open(dir, pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := &exitAt{Engine: base, at: 2}
	n := newNode(t, s)
	given, in := txstatusImage(t, h)
	if out, err := n.p.Image(n.ctx, h, kernelwasm.Bytes(), given, in, time.Unix(1764547200, 0)); err != nil || !out.Wrote {
		t.Fatalf("the image: %+v %v", out, err)
	}
	// The request's view pass and its one job, which writes its admitting step (the first write armed).
	s.armed.Store(true)
	e, err := n.p.Enter(n.ctx, h, say(), sayAt)
	if err != nil || !e.Wrote || !e.Thread.Defined() {
		t.Fatalf("the request: %+v %v", e, err)
	}
	th := e.Thread
	// The handler's due call, its own job (the due service's; made here at once, or by the node's
	// service first): the process exits at its write.
	_, err = n.p.Due(n.ctx, h, th, time.Now())
	t.Fatalf("the child was not stopped at the handler's due call: %v", err)
}

// Kernel-app stage 3, A.9 1 and 2. A crash between a request's commit step and its handler's step
// (the process killed at the job's due call) loses nothing: a new host on the same pebble home starts
// its durable due service, which is told the admitting step's save again from its progress and makes the
// due call; the handler's step lands once (its fact stated once; the thread's steps: the commit step
// and the handler's). A start again tells everything again: nothing more is written. And a repeat
// Pool.Due for the thread writes nothing: no save, "nothing to do".
func TestCrashBetweenCommitAndHandler(t *testing.T) {
	if os.Getenv("DUE_CRASH_DIR") != "" {
		t.Skip("in the child")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestCrashChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), "DUE_CRASH_DIR="+dir)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("the child: %v\n%s", err, out)
	}
	s, err := pebble.Open(dir, pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	n := newNode(t, s)
	// After the crash: the entry and its commit step, nothing of the handler.
	if got := len(n.facts(said)); got != 0 {
		t.Fatalf("the handler ran before the crash: %d", got)
	}
	th := n.lastThread()
	if k := n.steps(th); k != 1 {
		t.Fatalf("%d steps of the request's thread", k)
	}
	n.start()
	n.caughtUp()
	if got := len(n.facts(said)); got != 1 {
		t.Fatalf("the handler's fact stated %d times", got)
	}
	if k := n.steps(th); k != 2 {
		t.Fatalf("%d steps of the request's thread: want the commit step and the handler's", k)
	}
	// A repeat Pool.Due writes nothing (no save takes a number); the thread stays ended.
	low := s.Low()
	d, err := n.p.Due(n.ctx, h, th, time.Now())
	if err != nil || d.Stepped || !n.ended(th) || s.Low() != low {
		t.Fatalf("%+v %v: ended %v, %d saves", d, err, n.ended(th), s.Low()-low)
	}
	n.close()
	// A start again: told from its progress, nothing owed; nothing written.
	n2 := newNode(t, s)
	defer n2.close()
	low = s.Low()
	n2.start()
	n2.caughtUp()
	if got := len(n2.facts(said)); got != 1 || n2.steps(th) != 2 || s.Low() != low {
		t.Fatalf("after a start again: %d facts, %d steps, %d saves", got, n2.steps(th), s.Low()-low)
	}
}

// plan-ka-stage5 7.2-7 (D-3): a due call for a thread with nothing to do — a say request's thread,
// its handler's step written, ended — is answered 204 with an empty body by the kernel, and nothing
// is written: on the writer (Writer.Enter of {due: T}) the response is 204, empty, Wrote false; the
// pool's due call (Pool.Due) has Stepped false; no save took a number and the instance's keys are
// as they were.
func TestDueNothingToDo(t *testing.T) {
	s := mem.New()
	t.Cleanup(func() { s.Close() })
	n := newNode(t, s)
	defer n.close()
	n.boot(h)
	th := n.commit(h, 1)
	if d, err := n.p.Due(n.ctx, h, th, time.Now()); err != nil || !d.Stepped || !n.ended(th) {
		t.Fatalf("the handler's due call: %+v %v, ended %v", d, err, n.ended(th))
	}
	low, keys := s.Low(), n.keys(h)
	if keys == "" {
		t.Fatal("the set's dump is empty")
	}
	var out pool.Entered
	if err := n.p.Job(n.ctx, h, func(w *pool.Writer) error {
		var err error
		out, err = w.Enter(map[string]any{"due": th}, time.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if out.Response == nil || out.Response.Status != 204 || len(out.Response.Body) != 0 || out.Wrote || out.Reruns != 0 {
		t.Fatalf("{due: T} on an ended thread: %+v (response %+v), want 204, an empty body, nothing written", out, out.Response)
	}
	d, err := n.p.Due(n.ctx, h, th, time.Now())
	if err != nil || d.Stepped {
		t.Fatalf("Pool.Due on an ended thread: %+v %v", d, err)
	}
	if s.Low() != low || n.keys(h) != keys || n.steps(th) != 2 {
		t.Fatalf("written: %d saves, keys changed %v, %d steps of T", s.Low()-low, n.keys(h) != keys, n.steps(th))
	}
}

// keys: every key of handle's set with its value, as text (a dump to compare).
func (n *node) keys(handle string) string {
	n.t.Helper()
	var b strings.Builder
	if err := n.p.View(n.ctx, handle, func(v store.View) error {
		rows, err := v.Keys(nil, nil, 0, false)
		for _, r := range rows {
			fmt.Fprintf(&b, "%x=%x\n", r.Key, r.Value)
		}
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return b.String()
}
