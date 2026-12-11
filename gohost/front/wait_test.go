package front

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/due"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	signedreq "github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/tell"
)

// Design 2d, the front's wait over a real pool: an instance "a" of the kernel's test program
// (kernel-zig/test/call/next.wasm), its saves told to the front's Service. A request is held only by
// a thread answered from outside (D2): the instance holds the kernel service `signer`; a request
// waits on a signing thread (/awaitthread on one /sign-nowait made) and the test hands the answer in
// (/kernel/sign, signed by the instance's own key) when it chooses.

var waitRows = []any{
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/boom", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/sign-nowait", "role": "user", "handler": "next.main.sign"},
	map[string]any{"kind": "request", "path": "/awaitthread", "role": "user", "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/awaitthread-open", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/selfwait", "role": "user", "handler": "next.main.selfwait"},
	map[string]any{"kind": "request", "path": "/kernel/sign", "role": "user", "handler": "kernel.sign"},
}

// failing: a store whose writers' pointer-moving commits fail while `fail` is above 0 and the
// `skip` before them have passed (each failure counts `fail` down).
type failing struct {
	store.Engine
	mu         sync.Mutex
	skip, fail int
}

func (e *failing) Writer(set string) (store.Store, error) {
	w, err := e.Engine.Writer(set)
	if err != nil {
		return nil, err
	}
	return &failingStore{Store: w, e: e}, nil
}

type failingStore struct {
	store.Store
	e      *failing
	moving bool
}

// Begin: every batch is a write (stage S2: write 2 moves no pointer; its guard is the latest
// kernel/step, held) — each is counted at its commit.
func (s *failingStore) Begin() error { s.moving = true; return s.Store.Begin() }

func (s *failingStore) Commit() error {
	if s.moving {
		s.moving = false
		s.e.mu.Lock()
		fail := false
		if s.e.skip > 0 {
			s.e.skip--
		} else if s.e.fail > 0 {
			s.e.fail--
			fail = true
		}
		s.e.mu.Unlock()
		if fail {
			s.Store.Rollback()
			return errors.New("disk on fire")
		}
	}
	return s.Store.Commit()
}

func (s *failingStore) Step(st store.Step) error { return s.Store.(store.Conditional).Step(st) }

func (s *failingStore) Hold(rs ...store.Range) error { return s.Store.(store.Conditional).Hold(rs...) }

func (s *failingStore) Chain(p store.ChainPart) error {
	return s.Store.(store.Conditional).Chain(p)
}

// waitFront: a Front over a pool of b's engine with instance "a" (its identity ik); the store's
// saves told to the front's Service by a tell.Tool (as the host does).
func waitFront(t *testing.T, b enginetest.Backend) (*Front, *ec.PrivateKey) {
	f, _, ik := waitFrontOn(t, b)
	return f, ik
}

// waitFrontOn: the same, with its store (one that fails on demand).
func waitFrontOn(t *testing.T, b enginetest.Backend) (*Front, *failing, *ec.PrivateKey) {
	t.Helper()
	return waitFrontWith(t, b)
}

// waitFrontWith: waitFrontOn, with more services told by the tool.
func waitFrontWith(t *testing.T, b enginetest.Backend, more ...tell.Service) (*Front, *failing, *ec.PrivateKey) {
	t.Helper()
	ik, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	e, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	s := &failing{Engine: mem.New()}
	p, err := pool.New(pool.Config{Engine: e, Store: s, Size: 2})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	f := New(Options{Pool: p, Stopped: func(h string) bool { return h != "a" }, AnswerWait: 20 * time.Second, Log: quietLog()})
	d := due.New(p, quietLog())
	tl, err := tell.New(tell.Config{Store: s, Log: quietLog()}, append([]tell.Service{f.Service(), d.Service()}, more...)...)
	if err != nil {
		t.Fatal(err)
	}
	tl.Start()
	t.Cleanup(func() { d.Stop(); tl.Close() })
	wasm, err := os.ReadFile(filepath.Join("..", "..", "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := mh.Sum(wasm, mh.SHA2_256, -1)
	code := cid.NewCidV1(cid.Raw, h)
	err = p.Job(context.Background(), "a", func(w *pool.Writer) error {
		put := func(v any) cid.Cid {
			r, err := w.Op("put", v)
			if err != nil || r.Error != "" {
				t.Fatalf("put: %v %s", err, r.Error)
			}
			c, _ := dagcbor.Decode(r.OK)
			return c.(cid.Cid)
		}
		if r, err := w.Op("putblock", map[string]any{"cid": code, "bytes": wasm}); err != nil || r.Error != "" {
			t.Fatalf("putblock: %v %s", err, r.Error)
		}
		prog := put(map[string]any{"kind": "program", "name": "next", "app": "next", "code": map[string]any{"wasm": code}, "inputs": map[string]any{}, "services": []any{}, "description": ""})
		app := put(map[string]any{"kind": "app", "name": "next", "programs": map[string]any{"main": prog}})
		g := put(map[string]any{"kind": "genesis", "identity": ik.PubKey().Compressed(), "handle": "a", "routes": waitRows, "heads": map[string]any{"next/app": app},
			"services": map[string]any{"next": []any{"signer"}}})
		if r, err := w.Op("image", map[string]any{"image": g, "time": []any{1, 0}}); err != nil || r.Error != "" {
			t.Fatalf("image: %v %s", err, r.Error)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The genesis's step ran in the append's job (kernel-app stage 3).
	if answerOn(t, f, threadOfFirstStep(t, f))["answer"] == nil {
		t.Fatal("the genesis's step did not run in its job")
	}
	return f, s, ik
}

// threadOfFirstStep: the thread of instance a's first step (the genesis's).
func threadOfFirstStep(t *testing.T, f *Front) cid.Cid {
	t.Helper()
	var th cid.Cid
	if err := f.o.Pool.View(context.Background(), "a", func(c *pool.Call) error {
		r, err := c.Op("events", map[string]any{"name": "kernel/step", "limit": 1})
		if err != nil || r.Error != "" {
			t.Fatalf("events: %v %s", err, r.Error)
		}
		rows, _ := dagcbor.Decode(r.OK)
		th, _ = rows.([]any)[0].(map[string]any)["record"].(map[string]any)["thread"].(cid.Cid)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return th
}

// answerOn: the `answer` op's {answer?} of thread on a view of a.
func answerOn(t *testing.T, f *Front, thread cid.Cid) map[string]any {
	t.Helper()
	var out map[string]any
	if err := f.o.Pool.View(context.Background(), "a", func(c *pool.Call) error {
		r, err := c.Op("answer", thread)
		if err != nil || r.Error != "" {
			t.Fatalf("answer: %v %s", err, r.Error)
		}
		out, err = dagcbor.Map(r.OK)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// until: f true within a while (the due service's work is its own goroutine's).
func until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !f(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not within 20s", what)
		}
	}
}

// commitOnly: CHECK and COMMIT of a request to path, as the front makes them, without the front's
// wait: the committed map.
func commitOnly(t *testing.T, f *Front, path string) map[string]any {
	t.Helper()
	return commitRecord(t, f, Record{Method: "POST", Path: path}.value())
}

// commitRecord: commitOnly of a request record.
func commitRecord(t *testing.T, f *Front, rec map[string]any) map[string]any {
	t.Helper()
	a := arrival(rec, 0, time.Now())
	var checked kernel.Reply
	if err := f.o.Pool.View(context.Background(), "a", func(c *pool.Call) (err error) {
		checked, err = c.Check(a)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var c pool.Committed
	if err := f.o.Pool.Job(context.Background(), "a", func(w *pool.Writer) (err error) {
		c, err = w.Commit(a, checked)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cm, ok := committedOf(c.Reply)
	if !ok {
		t.Fatalf("not committed: %s", c.Reply.Error)
	}
	return cm
}

// serve: a request to path through the whole front flow (CHECK, COMMIT, the wait).
func serve(f *Front, path string) *httptest.ResponseRecorder {
	return serveRecord(f, Record{Method: "POST", Path: path}.value())
}

// serveRecord: serve of a request record.
func serveRecord(f *Front, rec map[string]any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	ctx := context.Background()
	f.answer(ctx, ctx, w, "a", 0, rec)
	return w
}

// signedRecord: a `signed` request record to path from `from` to the instance whose key is `to`.
func signedRecord(t *testing.T, from, to *ec.PrivateKey, path string, body []byte) map[string]any {
	t.Helper()
	w, err := wallet.NewCompletedProtoWallet(from)
	if err != nil {
		t.Fatal(err)
	}
	r := Record{Method: "POST", Path: path, Body: body}
	sig, err := signedreq.Signature(context.Background(), w, to.PubKey().Compressed(), r.Payload())
	if err != nil {
		t.Fatal(err)
	}
	r.Signature = sig
	return r.value()
}

// captured: a wallet wire that keeps the request frame go-sdk's client makes (and answers nothing).
type captured struct{ frame []byte }

func (c *captured) TransmitToWallet(_ context.Context, m []byte) ([]byte, error) {
	c.frame = m
	return nil, errors.New("captured")
}

// signingThread (D2): a signing thread of instance "a" (/sign-nowait: go-sdk's createSignature
// frame), and the hand-in that answers it — go-sdk's answer, POST /kernel/sign signed by ik, the
// instance's own key — for the test to send when it chooses.
func signingThread(t *testing.T, f *Front, ik *ec.PrivateKey) (cid.Cid, map[string]any) {
	t.Helper()
	c := &captured{}
	_, _ = (&substrates.WalletWireTransceiver{Wire: c}).CreateSignature(context.Background(), wallet.CreateSignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "certificate signature"},
		KeyID:      "k1", Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}}, Data: []byte("the waited-on bytes")}, "")
	if c.frame == nil {
		t.Fatal("go-sdk made no frame")
	}
	stranger, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	cm := commitRecord(t, f, signedRecord(t, stranger, ik, "/sign-nowait", c.frame))
	th, _ := cm["thread"].(cid.Cid)
	until(t, "/sign-nowait answered", func() bool { return answerOn(t, f, th)["answer"] != nil })
	ans, _ := answerOn(t, f, th)["answer"].(map[string]any)
	body, _ := ans["body"].([]byte)
	m, err := dagcbor.Map(body)
	st, _ := m["thread"].(cid.Cid)
	if err != nil || !st.Defined() {
		t.Fatalf("/sign-nowait: %v", cm)
	}
	wl, err := wallet.NewCompletedProtoWallet(ik)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := substrates.NewWalletWireProcessor(wl).TransmitToWallet(context.Background(), c.frame)
	if err != nil || len(frame) == 0 || frame[0] != 0 {
		t.Fatalf("go-sdk's answer: %x %v", frame, err)
	}
	return st, signedRecord(t, ik, ik, "/kernel/sign", dagcbor.MustEncode(map[string]any{"thread": st, "frame": frame}))
}

// awaiting: a request record from a stranger to "a" that waits on the thread st (/awaitthread).
func awaiting(t *testing.T, ik *ec.PrivateKey, st cid.Cid) map[string]any {
	t.Helper()
	stranger, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return signedRecord(t, stranger, ik, "/awaitthread", st.Bytes())
}

// Stage S2: a request that must wait registers, then reads its thread's answer (the kernel's `answer`
// op), then waits. A waiter registered AFTER the thread's last step was saved (told to the front's
// service with no waiter) still answers, at once. One that waits is woken by each step's save told,
// and reads again. A failed thread's client gets its error (500); its latest step ends failed.
func TestWaitThreadFact(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			f, ik := waitFront(t, b)
			ctx := context.Background()
			// Committed waiting on a signing thread; then woken and finished by the hand-in of its
			// answer (its fact saved, handed over with no waiter); only then the waiter.
			st, answer := signingThread(t, f, ik)
			cm := commitRecord(t, f, awaiting(t, ik, st))
			thread, _ := cm["thread"].(cid.Cid)
			if cm["state"] != "waiting" || !thread.Defined() {
				t.Fatalf("%v", cm)
			}
			if w := serveRecord(f, answer); w.Code != 202 { // the signing thread's next step: no answer of its own
				t.Fatalf("the hand-in: %d %s", w.Code, w.Body)
			}
			if f.Waiting() != 0 {
				t.Fatal("a waiter before any wait")
			}
			w := httptest.NewRecorder()
			start := time.Now()
			f.await(ctx, ctx, w, "a", thread)
			if w.Code != 200 || time.Since(start) > 5*time.Second || f.Waiting() != 0 {
				t.Fatalf("the late waiter: %d %s after %v", w.Code, w.Body, time.Since(start))
			}
			if m, err := dagcbor.Map(w.Body.Bytes()); err != nil || m["resolved"] == nil {
				t.Fatalf("%v %v", m, err)
			}
			// A waiter registered first: woken when the fact's save is told, when the hand-in finishes its thread.
			st2, answer2 := signingThread(t, f, ik)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- serveRecord(f, awaiting(t, ik, st2)) }()
			deadline := time.Now().Add(10 * time.Second)
			for f.Waiting() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if f.Waiting() != 1 {
				t.Fatal("the request is not waiting")
			}
			if w := serveRecord(f, answer2); w.Code != 202 {
				t.Fatalf("the hand-in: %d %s", w.Code, w.Body)
			}
			select {
			case w := <-done:
				if m, err := dagcbor.Map(w.Body.Bytes()); w.Code != 200 || err != nil || m["resolved"] == nil {
					t.Fatalf("%d %v %v", w.Code, m, err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the waiting request was not answered")
			}
			// A failed thread (the handler exits 1): its fact says errored; the client's error is the
			// fact's thread's response (500, the error's text), read as any waiter reads it.
			bm := commitOnly(t, f, "/boom")
			bt, _ := bm["thread"].(cid.Cid)
			w = httptest.NewRecorder()
			f.await(ctx, ctx, w, "a", bt)
			if w.Code != 500 {
				t.Fatalf("the failed thread's client: %d %s", w.Code, w.Body)
			}
			var fact map[string]any
			if err := f.o.Pool.View(ctx, "a", func(c *pool.Call) error {
				r, err := c.Op("events", map[string]any{"name": threadFact(bt), "latest": true})
				if err != nil || r.Error != "" {
					return errors.Join(err, errors.New(r.Error))
				}
				rows, _ := dagcbor.Decode(r.OK)
				fact = rows.([]any)[0].(map[string]any)["record"].(map[string]any)
				p, err := c.Op("get", fact["kernel"])
				if err != nil || p.Error != "" {
					return errors.Join(err, errors.New(p.Error))
				}
				part, _ := dagcbor.Decode(p.OK)
				fact["part"] = part
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			// its latest step: the handler's, ending failed (a link to {kind, message})
			if end, _ := fact["part"].(map[string]any)["end"].(map[string]any); end["failed"] == nil || fact["thread"] != bt {
				t.Fatalf("the failed thread's latest step: %v", fact)
			}
		})
	}
}

// A handler's due call that fails (kernel-app stage 3: its write refused) is made again by the due
// service: the COMMIT landed, the client waits, and is answered once the call is made again; each
// thread's steps stated once.
func TestWaitNotProcessed(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			f, s, _ := waitFrontOn(t, b)
			s.mu.Lock()
			s.skip, s.fail = 1, 1 // the COMMIT passes; the handler's due call fails
			s.mu.Unlock()
			if w := serve(f, "/ping"); w.Code != 200 {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			if err := f.o.Pool.View(context.Background(), "a", func(c *pool.Call) error {
				r, err := c.Op("events", map[string]any{"prefix": ThreadFacts})
				if err != nil || r.Error != "" {
					t.Fatalf("events: %v %s", err, r.Error)
				}
				rows, _ := dagcbor.Decode(r.OK)
				by := map[string]int{}
				for _, x := range rows.([]any) {
					by[x.(map[string]any)["name"].(string)]++
				}
				// the image's thread (its one step, kernel.genesis: kernel-app stage 4) and the
				// request's (its admitting step and its handler's)
				if len(by) != 2 {
					t.Fatalf("%v: want the image's and the request's threads", by)
				}
				ones, twos := 0, 0
				for _, n := range by {
					switch n {
					case 1:
						ones++
					case 2:
						twos++
					}
				}
				if ones != 1 || twos != 1 {
					t.Fatalf("%v: want one thread of one step and one of two", by)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The front's Service (plan-host-events.md B-2, live on `kernel/thread/`): a thread's fact wakes the
// waiter of (handle, that name); the waiter of another thread, and another handle's waiter of the same
// name, are not woken; Stopping ends the waits.
func TestService(t *testing.T) {
	b := enginetest.Backends()[0]
	f, ik := waitFront(t, b)
	if sv := f.Service(); sv.Durable || len(sv.Patterns) != 1 || sv.Patterns[0] != (tell.Pattern{Prefix: ThreadFacts}) {
		t.Fatalf("%+v", sv)
	}
	st, answer := signingThread(t, f, ik)
	cm := commitRecord(t, f, awaiting(t, ik, st))
	th, _ := cm["thread"].(cid.Cid)
	if cm["state"] != "waiting" || !th.Defined() {
		t.Fatalf("%v", cm)
	}
	k, ch := f.ws.add("a", th)
	defer f.ws.remove(k, ch)
	ko, cho := f.ws.add("b", th) // another handle's waiter of the same name
	defer f.ws.remove(ko, cho)
	kt, cht := f.ws.add("a", testCID()) // a waiter of a thread with no fact
	defer f.ws.remove(kt, cht)
	woken := func(ch chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-time.After(200 * time.Millisecond):
			return false
		}
	}
	commitRecord(t, f, answer) // wakes /awaitthread: its thread's fact, and the signing thread's
	if !woken(ch) || woken(cho) || woken(cht) || f.Waiting() != 2 {
		t.Fatal("the thread's fact did not wake its waiter alone")
	}
	if threadFact(th) != ThreadFacts+th.String() {
		t.Fatalf("the fact's name: %s", threadFact(th))
	}
	f.Stopping()
	select {
	case <-f.ws.stop.Done():
	default:
		t.Fatal("Stopping did not end the waits")
	}
}

// Kernel-app stage 1: the same unsigned request twice is one thread. A copy sent while the first
// waits is not logged again: its CHECK names the thread and the front follows it, so both are
// woken by the one thread's end and answered the same; a copy sent after it ended is answered at once.
func TestSameRequestFollowsItsThread(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			f, ik := waitFront(t, b)
			st, answer := signingThread(t, f, ik)
			rec := Record{Method: "POST", Path: "/awaitthread-open", Body: st.Bytes()}.value()
			done := make(chan *httptest.ResponseRecorder, 2)
			waiters := func(n int) {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				for f.Waiting() < n && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				if f.Waiting() != n {
					t.Fatalf("%d waiting, want %d", f.Waiting(), n)
				}
			}
			go func() { done <- serveRecord(f, rec) }()
			waiters(1)
			go func() { done <- serveRecord(f, rec) }()
			waiters(2)
			if w := serveRecord(f, answer); w.Code != 202 {
				t.Fatalf("the hand-in: %d %s", w.Code, w.Body)
			}
			var bodies [][]byte
			for range 2 {
				select {
				case w := <-done:
					if m, err := dagcbor.Map(w.Body.Bytes()); w.Code != 200 || err != nil || m["resolved"] == nil {
						t.Fatalf("%d %v %v", w.Code, m, err)
					}
					bodies = append(bodies, w.Body.Bytes())
				case <-time.After(15 * time.Second):
					t.Fatal("a copy was not answered")
				}
			}
			if !bytes.Equal(bodies[0], bodies[1]) {
				t.Fatalf("two answers: %s / %s", bodies[0], bodies[1])
			}
			// After it ended: answered at once, the same.
			start := time.Now()
			w := serveRecord(f, rec)
			if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), bodies[0]) || time.Since(start) > 5*time.Second {
				t.Fatalf("the copy after: %d %s after %v", w.Code, w.Body, time.Since(start))
			}
			// One entry: the route's request fact stated once.
			if err := f.o.Pool.View(context.Background(), "a", func(c *pool.Call) error {
				r, err := c.Op("events", map[string]any{"prefix": "kernel/request/"})
				if err != nil || r.Error != "" {
					return errors.Join(err, errors.New(r.Error))
				}
				rows, _ := dagcbor.Decode(r.OK)
				n := 0
				for _, x := range rows.([]any) {
					if strings.Contains(x.(map[string]any)["name"].(string), "awaitthread-open") {
						n++
					}
				}
				if n != 1 {
					t.Fatalf("%d entries of the request, want 1", n)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}
