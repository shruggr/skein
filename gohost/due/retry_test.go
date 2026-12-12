package due_test

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
)

// h2: a second instance of the txstatus fixture.
const h2 = "ts2"

// holding: a store whose writes of one thread's steps are refused (its step's write fails, nothing
// written) until released: an owed step that cannot run.
type holding struct {
	store.Engine
	mu   sync.Mutex
	held cid.Cid
}

func (e *holding) hold(th cid.Cid) { e.mu.Lock(); e.held = th; e.mu.Unlock() }
func (e *holding) release()        { e.mu.Lock(); e.held = cid.Undef; e.mu.Unlock() }
func (e *holding) isHeld(th cid.Cid) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.held.Defined() && e.held.Equals(th)
}

func (e *holding) Writer(set string) (store.Store, error) {
	w, err := e.Engine.Writer(set)
	if err != nil {
		return w, err
	}
	return &holdingWriter{Store: w, e: e}, nil
}

type holdingWriter struct {
	store.Store
	e      *holding
	refuse bool
}

func (w *holdingWriter) Begin() error { w.refuse = false; return w.Store.Begin() }

func (w *holdingWriter) Step(st store.Step) error {
	if w.e.isHeld(st.Thread) {
		w.refuse = true
	}
	return w.Store.(store.Conditional).Step(st)
}

func (w *holdingWriter) Commit() error {
	if w.refuse {
		w.refuse = false
		w.Store.Rollback()
		return errors.New("held: the thread's step is refused")
	}
	return w.Store.Commit()
}

func (w *holdingWriter) Hold(rs ...store.Range) error { return w.Store.(store.Conditional).Hold(rs...) }
func (w *holdingWriter) Chain(p store.ChainPart) error {
	return w.Store.(store.Conditional).Chain(p)
}

// boot: the txstatus fixture as instance handle.
func (n *node) boot(handle string) {
	n.t.Helper()
	given, in := txstatusImage(n.t, handle)
	if out, err := n.p.Image(n.ctx, handle, kernelwasm.Bytes(), given, in, time.Unix(1764547200, 0)); err != nil || !out.Wrote {
		n.t.Fatalf("the image: %+v %v", out, err)
	}
}

// sayN: a say request of its own (value v), and its time.
func sayN(v int64) (map[string]any, time.Time) {
	body := dagcbor.MustEncode(map[string]any{"name": said, "value": v})
	return map[string]any{"request": map[string]any{"record": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/txstatus/say", "query": "", "headers": map[string]any{}, "body": body}}}},
		time.Unix(1764547300+v, 0)
}

// commit: say request v's view pass and its one job on handle (pool.Pool.Enter), which writes its
// admitting step; the thread it opened.
func (n *node) commit(handle string, v int64) cid.Cid {
	n.t.Helper()
	a, at := sayN(v)
	e, err := n.p.Enter(n.ctx, handle, a, at)
	if err != nil || !e.Wrote || !e.Thread.Defined() {
		n.t.Fatalf("the request: %+v %v", e, err)
	}
	return e.Thread
}

// stepsOn: the steps of thread on handle (its place-0 rows of kernel/thread/<thread>).
func (n *node) stepsOn(handle string, thread cid.Cid) int {
	n.t.Helper()
	k := 0
	for _, f := range n.factsOn(handle, due.ThreadFacts+thread.String()) {
		if f.I == 0 {
			k++
		}
	}
	return k
}

// saidOn: how many times handle's say handlers stated `said`.
func (n *node) saidOn(handle string) int {
	n.t.Helper()
	return len(n.factsOn(handle, said))
}

// waitFor: cond true within 20 s, or the test fails.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not within 20 s", what)
		}
	}
}

// plan-ka-onestep section 10: one owed step that cannot run holds up no other. x's handler step is
// refused while held (told first); y's, of the same instance, and z's, of another, land meanwhile;
// released, x's call made again lands, once. The progress then catches up.
func TestHeldStepHoldsNoOther(t *testing.T) {
	base, err := pebble.Open(t.TempDir(), pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer base.Close()
	e := &holding{Engine: base}
	n := newNode(t, e)
	defer n.close()
	n.boot(h)
	n.boot(h2)
	x := n.commit(h, 1)
	y := n.commit(h, 2)
	z := n.commit(h2, 3)
	e.hold(x)
	n.start()
	waitFor(t, "y's handler step (same instance)", func() bool { return n.stepsOn(h, y) == 2 })
	waitFor(t, "z's handler step (another instance)", func() bool { return n.stepsOn(h2, z) == 2 })
	if k := n.stepsOn(h, x); k != 1 {
		t.Fatalf("the held thread: %d steps", k)
	}
	e.release()
	waitFor(t, "x's handler step after the release", func() bool { return n.stepsOn(h, x) == 2 })
	n.caughtUp()
	if n.stepsOn(h, x) != 2 || n.stepsOn(h, y) != 2 || n.saidOn(h) != 2 || n.saidOn(h2) != 1 {
		t.Fatalf("steps x %d, y %d; said %d, %d", n.stepsOn(h, x), n.stepsOn(h, y), n.saidOn(h), n.saidOn(h2))
	}
}

// TestCrashHeldChild is the child of TestCrashWithOneHeld: it commits x and y, holds x's handler
// step, lets the due service land y's, and exits the process (code 3) while x's call is failing.
func TestCrashHeldChild(t *testing.T) {
	dir := os.Getenv("DUE_HELD_DIR")
	if dir == "" {
		t.Skip("run by TestCrashWithOneHeld")
	}
	base, err := pebble.Open(dir, pebble.Options{})
	if err != nil {
		t.Fatal(err)
	}
	e := &holding{Engine: base}
	n := newNode(t, e)
	n.boot(h)
	x := n.commit(h, 1)
	y := n.commit(h, 2)
	e.hold(x)
	n.start()
	waitFor(t, "y's handler step", func() bool { return n.stepsOn(h, y) == 2 })
	if n.stepsOn(h, x) != 1 {
		t.Fatal("the held step landed")
	}
	os.Exit(3)
}

// plan-ka-onestep section 10: a crash with several owed steps, one failing. A new host on the same
// home tells from its progress (below x's save): x's handler step lands once, y's is not run again.
func TestCrashWithOneHeld(t *testing.T) {
	if os.Getenv("DUE_HELD_DIR") != "" {
		t.Skip("in the child")
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run", "^TestCrashHeldChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), "DUE_HELD_DIR="+dir)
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
	defer n.close()
	if n.saidOn(h) != 1 {
		t.Fatalf("before the start: said %d times, want y's once", n.saidOn(h))
	}
	n.start()
	n.caughtUp()
	if got := n.saidOn(h); got != 2 {
		t.Fatalf("said %d times, want x's and y's, once each", got)
	}
	var threads []cid.Cid
	if err := n.p.View(n.ctx, h, func(v store.View) error {
		fs, err := store.Under(v, store.StepFact)
		for _, f := range fs {
			if f.Name != store.StepFact {
				continue
			}
			st, err := store.ReadStep(v, f.Record)
			if err != nil {
				return err
			}
			threads = append(threads, st.Thread)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, th := range threads {
		if k := n.stepsOn(h, th); k > 2 {
			t.Fatalf("thread %s: %d steps", th, k)
		}
	}
}
