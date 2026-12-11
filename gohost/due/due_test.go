package due_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/pebble"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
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
	eng, err := kernel.NewEngine(enginetest.Backends()[0].New(), kernelwasm.Bytes(), fuelwasm.Bytes())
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

// say: the say request's arrival (body {name: said, value: 1}).
func say() map[string]any {
	body := dagcbor.MustEncode(map[string]any{"name": said, "value": int64(1)})
	return map[string]any{"request": map[string]any{"kind": "request", "payload": map[string]any{"method": "POST", "path": "/txstatus/say", "query": "", "headers": map[string]any{}, "body": body}},
		"time": []any{int64(1764547300), int64(0)}}
}

// rows: h's facts of name (events), on a view.
func (n *node) rows(name string) []any {
	n.t.Helper()
	var out []any
	if err := n.p.View(n.ctx, h, func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": name})
		if err != nil || r.Error != "" {
			n.t.Fatalf("events: %v %s", err, r.Error)
		}
		v, err := r.Value()
		out, _ = v.([]any)
		return err
	}); err != nil {
		n.t.Fatal(err)
	}
	return out
}

// steps: the place-0 rows of kernel/thread/<thread> (its steps).
func (n *node) steps(thread cid.Cid) int {
	k := 0
	for _, x := range n.rows(due.ThreadFacts + thread.String()) {
		if v, _ := x.(map[string]any)["version"].(map[string]any); v["i"] == int64(0) {
			k++
		}
	}
	return k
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
	src, err := s.Writer("boot/" + h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.p.Boot(n.ctx, h, src, fixture.TxstatusArgs(t, src, h)); err != nil {
		t.Fatal(err)
	}
	a := say()
	var r kernel.Reply
	if err := n.p.View(n.ctx, h, func(c *pool.Call) (err error) { r, err = c.Check(a); return err }); err != nil {
		t.Fatal(err)
	}
	s.armed.Store(true)
	var c pool.Committed
	if err := n.p.Job(n.ctx, h, func(w *pool.Writer) (err error) { c, err = w.Commit(a, r); return err }); err != nil {
		t.Fatal(err)
	}
	// The handler's due call, its own job (the due service's; made here at once, or by the node's
	// service first): the process exits at its write.
	v, err := c.Reply.Value()
	m, _ := v.(map[string]any)
	com, _ := m["committed"].(map[string]any)
	th, _ := com["thread"].(cid.Cid)
	if err != nil || !th.Defined() {
		t.Fatalf("the COMMIT: %v %v", v, err)
	}
	_, err = n.p.Due(n.ctx, h, th, time.Now())
	t.Fatalf("the child was not stopped at the handler's due call: %v", err)
}

// Kernel-app stage 3, A.9 1 and 2. A crash between a request's commit step and its handler's step
// (the process killed at the job's due call) loses nothing: a new host on the same pebble home starts
// its durable due service, which is told the COMMIT's save again from its progress and makes the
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
	if got := len(n.rows(said)); got != 0 {
		t.Fatalf("the handler ran before the crash: %d", got)
	}
	rq := n.rows("kernel/step")
	last, _ := rq[len(rq)-1].(map[string]any)["record"].(map[string]any)
	th, ok := last["thread"].(cid.Cid)
	if !ok {
		t.Fatalf("the latest step: %v", last)
	}
	if k := n.steps(th); k != 1 {
		t.Fatalf("%d steps of the request's thread", k)
	}
	n.start()
	n.caughtUp()
	if got := len(n.rows(said)); got != 1 {
		t.Fatalf("the handler's fact stated %d times", got)
	}
	if k := n.steps(th); k != 2 {
		t.Fatalf("%d steps of the request's thread: want the commit step and the handler's", k)
	}
	// A repeat Pool.Due writes nothing (no save takes a number).
	low := s.Low()
	d, err := n.p.Due(n.ctx, h, th, time.Now())
	if err != nil || d.Stepped || d.State != "finished" || s.Low() != low {
		t.Fatalf("%+v %v: %d saves", d, err, s.Low()-low)
	}
	n.close()
	// A start again: told from its progress, nothing owed; nothing written.
	n2 := newNode(t, s)
	defer n2.close()
	low = s.Low()
	n2.start()
	n2.caughtUp()
	if got := len(n2.rows(said)); got != 1 || n2.steps(th) != 2 || s.Low() != low {
		t.Fatalf("after a start again: %d facts, %d steps, %d saves", got, n2.steps(th), s.Low()-low)
	}
}
