package kernel

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/store"
)

// The runner's additions (plan-go-host-g1-g2.md I.5): K1 Frame (the worker's handle()), K2 RunChain
// (in TestCases: every chain holder of the corpus replayed through it), K3 Done/Err (the runner
// ends at a panic as the worker exits), K4 Pending.

func newTestEngine(t *testing.T) *Engine {
	t.Helper()
	e, err := NewEngine(kernelWasm(t), EngineOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

// emptySet: a new empty set (GH2's mem: engine).
func emptySet(t *testing.T) store.Set {
	t.Helper()
	s, err := memEngine(t).Set("a", false)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func frameOf(t *testing.T, op string, v any) []byte {
	t.Helper()
	b, err := cbor.Encode(map[string]any{"op": op, "v": v})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// gated: a job that holds the runner until gate is closed (running is closed when it starts).
func gated(r *Runner) (gate chan struct{}, running chan struct{}, res chan error) {
	gate, running, res = make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := r.Do(func(*Instance) ([]byte, error) { close(running); <-gate; return nil, nil })
		res <- err
	}()
	<-running
	return
}

func waitPending(r *Runner, n int) {
	for r.Pending() != n {
		runtime.Gosched()
	}
}

// TestFrameWorkerOps: idle and stop answered by the runner itself ({ok: null}); a start's reply is
// Start's and the drain runs before the next job; the jobs behind a stop get ErrStopped; Err is nil.
func TestFrameWorkerOps(t *testing.T) {
	e := newTestEngine(t)
	r, err := e.Run(emptySet(t), Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	got, err := r.Frame(frameOf(t, "idle", nil))
	if err != nil || !bytes.Equal(got, okNull()) {
		t.Fatalf("idle: %v %s", err, hx(got))
	}
	// start: the reply is Start's (compared with a direct Instance over a like set).
	direct, err := e.Open(emptySet(t), Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	want, err := direct.Start()
	direct.Close()
	if err != nil {
		t.Fatal(err)
	}
	got, err = r.Frame(frameOf(t, "start", nil))
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("start: %v\n  got  %s\n  want %s", err, hx(got), hx(want))
	}
	// stop: {ok: null}; a job queued behind it gets ErrStopped; later calls too.
	gate, _, first := gated(r)
	stopped := make(chan []byte, 1)
	go func() { b, _ := r.Frame(frameOf(t, "stop", nil)); stopped <- b }()
	waitPending(r, 2)
	behind := make(chan error, 1)
	go func() { _, err := r.Frame(frameOf(t, "idle", nil)); behind <- err }()
	waitPending(r, 3)
	close(gate)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if b := <-stopped; !bytes.Equal(b, okNull()) {
		t.Fatalf("stop: %s", hx(b))
	}
	if err := <-behind; !errors.Is(err, ErrStopped) {
		t.Fatalf("behind the stop: %v", err)
	}
	<-r.Done()
	if r.Err() != nil {
		t.Fatalf("Err after a stop: %v", r.Err())
	}
	if _, err := r.Frame(frameOf(t, "idle", nil)); !errors.Is(err, ErrStopped) {
		t.Fatalf("after the stop: %v", err)
	}
	if r.Pending() != 0 {
		t.Fatalf("pending %d", r.Pending())
	}
	if err := r.Stop(); err != nil {
		t.Fatal(err)
	}
}

// failGet: a store whose reads fail (a host failure: the kernel is trapped, "kernel fault").
type failGet struct{ store.Set }

func (failGet) Get([]byte) ([]byte, bool, error) { return nil, false, errors.New("the disk is gone") }
func (failGet) Has([]byte) (bool, error)         { return false, errors.New("the disk is gone") }

// TestFrameError: an error from Call is the reply {error: "<op>: <message>"}, the runner goes on.
func TestFrameError(t *testing.T) {
	e := newTestEngine(t)
	s := failGet{emptySet(t)}
	r, err := e.Run(s, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Stop()
	cid := cbor.OfRaw([]byte("x"))
	got, err := r.Frame(frameOf(t, "get", cid))
	if err != nil {
		t.Fatal(err)
	}
	v, err := cbor.Decode(got)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := v.(map[string]any)["error"].(string)
	if !strings.HasPrefix(msg, "get: ") || len(v.(map[string]any)) != 1 {
		t.Fatalf("reply %v", v)
	}
	// The same text the instance's own error gives.
	direct, err := e.Open(failGet{emptySet(t)}, Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer direct.Close()
	_, derr := direct.Call(frameOf(t, "get", cid))
	if derr == nil || msg != "get: "+derr.Error() {
		t.Fatalf("reply %q, the instance's error %v", msg, derr)
	}
	if got, err := r.Frame(frameOf(t, "idle", nil)); err != nil || !bytes.Equal(got, okNull()) {
		t.Fatalf("after the error: %v %s", err, hx(got))
	}
	if r.Err() != nil {
		t.Fatal(r.Err())
	}
}

// TestRunnerDies (K3): the job in which the instance panicked gets its reply; every job behind it
// and every later call gets ErrDead; Done is closed; Err is ErrDead. No corpus program panics the
// kernel, so the job marks its Instance dead itself (what a panic notice does: shim_peer.go).
func TestRunnerDies(t *testing.T) {
	e := newTestEngine(t)
	r, err := e.Run(emptySet(t), Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	gate, _, first := gated(r)
	dying := make(chan []byte, 1)
	go func() {
		b, err := r.Do(func(i *Instance) ([]byte, error) { i.dead = true; return []byte("the reply"), nil })
		if err != nil {
			t.Error(err)
		}
		dying <- b
	}()
	waitPending(r, 2)
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for k := 0; k < 3; k++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := r.Do(func(*Instance) ([]byte, error) { return nil, nil })
			errs <- err
		}()
		waitPending(r, 3+2*k)
		go func() { defer wg.Done(); _, err := r.Frame(frameOf(t, "idle", nil)); errs <- err }()
		waitPending(r, 4+2*k)
	}
	select {
	case <-r.Done():
		t.Fatal("ended before the dying job ran")
	default:
	}
	close(gate)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if b := <-dying; string(b) != "the reply" {
		t.Fatalf("the dying job's reply %q", b)
	}
	wg.Wait()
	close(errs)
	n := 0
	for err := range errs {
		n++
		if !errors.Is(err, ErrDead) {
			t.Fatalf("a job behind: %v", err)
		}
	}
	if n != 6 {
		t.Fatalf("%d jobs behind answered", n)
	}
	<-r.Done()
	if !errors.Is(r.Err(), ErrDead) {
		t.Fatalf("Err %v", r.Err())
	}
	if _, err := r.Do(func(*Instance) ([]byte, error) { return nil, nil }); !errors.Is(err, ErrDead) {
		t.Fatalf("a later Do: %v", err)
	}
	if _, err := r.Frame(frameOf(t, "idle", nil)); !errors.Is(err, ErrDead) {
		t.Fatalf("a later Frame: %v", err)
	}
	if r.Pending() != 0 {
		t.Fatalf("pending %d", r.Pending())
	}
	if err := r.Stop(); err != nil {
		t.Fatal(err)
	}
}

// TestRunnerPending (K4): the jobs queued plus the one running, under 20 concurrent Do.
func TestRunnerPending(t *testing.T) {
	e := newTestEngine(t)
	r, err := e.Run(emptySet(t), Hooks{})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Stop()
	if r.Pending() != 0 {
		t.Fatalf("idle: %d", r.Pending())
	}
	gate, _, first := gated(r)
	if r.Pending() != 1 {
		t.Fatalf("one running: %d", r.Pending())
	}
	var wg sync.WaitGroup
	release := make(chan struct{})
	for k := 0; k < 20; k++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = r.Do(func(*Instance) ([]byte, error) { <-release; return nil, nil })
		}()
	}
	waitPending(r, 21)
	close(gate)
	<-first
	waitPending(r, 20) // the first of the 20 running, 19 queued
	close(release)
	wg.Wait()
	if r.Pending() != 0 {
		t.Fatalf("after: %d", r.Pending())
	}
}
