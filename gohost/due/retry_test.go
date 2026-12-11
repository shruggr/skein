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
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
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
	src, err := n.s.Writer("boot/" + handle)
	if err != nil {
		n.t.Fatal(err)
	}
	if _, err := n.p.Boot(n.ctx, handle, src, fixture.TxstatusArgs(n.t, src, handle)); err != nil {
		n.t.Fatal(err)
	}
}

// sayN: a say request of its own (value v).
func sayN(v int64) map[string]any {
	body := dagcbor.MustEncode(map[string]any{"name": said, "value": v})
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/txstatus/say", "query": "", "headers": map[string]any{}, "body": body}},
		"time": []any{int64(1764547300) + v, int64(0)}}
}

// commit: a's CHECK on a view and its COMMIT in a job of handle; the thread it opened.
func (n *node) commit(handle string, a map[string]any) cid.Cid {
	n.t.Helper()
	var r kernel.Reply
	if err := n.p.View(n.ctx, handle, func(c *pool.Call) (err error) { r, err = c.Check(a); return err }); err != nil {
		n.t.Fatal(err)
	}
	var c pool.Committed
	if err := n.p.Job(n.ctx, handle, func(w *pool.Writer) (err error) { c, err = w.Commit(a, r); return err }); err != nil {
		n.t.Fatal(err)
	}
	v, err := c.Reply.Value()
	m, _ := v.(map[string]any)
	com, _ := m["committed"].(map[string]any)
	th, _ := com["thread"].(cid.Cid)
	if err != nil || !th.Defined() {
		n.t.Fatalf("the COMMIT: %v %v", v, err)
	}
	return th
}

// stepsOn: the steps of thread on handle (its place-0 rows of kernel/thread/<thread>).
func (n *node) stepsOn(handle string, thread cid.Cid) int {
	n.t.Helper()
	k := 0
	if err := n.p.View(n.ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": due.ThreadFacts + thread.String()})
		if err != nil || r.Error != "" {
			n.t.Fatalf("events: %v %s", err, r.Error)
		}
		v, err := r.Value()
		rows, _ := v.([]any)
		for _, x := range rows {
			if ver, _ := x.(map[string]any)["version"].(map[string]any); ver["i"] == int64(0) {
				k++
			}
		}
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return k
}

// saidOn: how many times handle's say handlers stated `said`.
func (n *node) saidOn(handle string) int {
	n.t.Helper()
	k := 0
	if err := n.p.View(n.ctx, handle, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": said})
		if err != nil || r.Error != "" {
			n.t.Fatalf("events: %v %s", err, r.Error)
		}
		v, err := r.Value()
		rows, _ := v.([]any)
		k = len(rows)
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return k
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
	x := n.commit(h, sayN(1))
	y := n.commit(h, sayN(2))
	z := n.commit(h2, sayN(3))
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
	x := n.commit(h, sayN(1))
	y := n.commit(h, sayN(2))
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
	for _, r := range n.rows("kernel/step") {
		if th, ok := r.(map[string]any)["record"].(map[string]any)["thread"].(cid.Cid); ok {
			threads = append(threads, th)
		}
	}
	for _, th := range threads {
		if k := n.stepsOn(h, th); k > 2 {
			t.Fatalf("thread %s: %d steps", th, k)
		}
	}
}
