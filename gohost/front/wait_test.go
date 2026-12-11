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
	"github.com/shruggr/skein/gohost/fuelwasm"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/kernelwasm"
	"github.com/shruggr/skein/gohost/pool"
	signedreq "github.com/shruggr/skein/gohost/signed"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
	"github.com/shruggr/skein/gohost/tell"
)

// Design 2d, the front's wait over a real pool: an instance "a" of the kernel's test program
// (kernel-zig/test/call/next.wasm), its saves told to the front's Service. The instance holds the
// kernel service `signer` and its pool the instance's wallet (kernel-app stage 8: a signing thread's
// one step asks it mid-step); a request waits on a signing thread (/awaitthread on one /sign-nowait
// made) whose step the test's store refuses until the test lets it go (holdStep): then the due
// service, making the call again, lands it.

var waitRows = []any{
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/boom", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/sign-nowait", "role": "user", "handler": "next.main.sign"},
	map[string]any{"kind": "request", "path": "/awaitthread", "role": "user", "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/awaitthread-open", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.awaitthread"},
	map[string]any{"kind": "request", "path": "/selfwait", "role": "user", "handler": "next.main.selfwait"},
	map[string]any{"kind": "request", "path": "/rooted", "role": "root", "handler": "next.main.handle"},
}

// failing: a store whose writers' batch commits fail while `fail` is above 0 and the
// `skip` before them have passed (each failure counts `fail` down); and that refuses every step of
// the held thread (holdStep). reply: the wallet's answer to an encrypt frame, if set (the test's
// scripted answer; else the instance's wallet answers).
type failing struct {
	store.Engine
	mu         sync.Mutex
	skip, fail int
	holding    bool
	holdAfter  int
	held       cid.Cid
	reply      []byte
}

// holdStep: the step written after the next n is refused, and every later step of its thread, until
// the returned release (then the due service's next call lands it).
func (e *failing) holdStep(n int) (release func()) {
	e.mu.Lock()
	e.holding, e.holdAfter, e.held = true, n, cid.Undef
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		e.holding, e.held = false, cid.Undef
		e.mu.Unlock()
	}
}

// heldThread: the thread whose steps are refused (cid.Undef: none yet).
func (e *failing) heldThread() cid.Cid {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.held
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
	batch  bool
	refuse bool
}

// Begin: every batch is a write — each is counted at its commit (a Commit with no batch is none).
func (s *failingStore) Begin() error { s.batch, s.refuse = true, false; return s.Store.Begin() }

func (s *failingStore) Commit() error {
	if s.batch {
		s.batch = false
		s.e.mu.Lock()
		fail := s.refuse
		if fail {
			s.refuse = false
		} else if s.e.skip > 0 {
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

// Step: the batch's step — refused at its commit if it is the held thread's (holdStep).
func (s *failingStore) Step(st store.Step) error {
	s.e.mu.Lock()
	if s.e.holding && !s.e.held.Defined() {
		if s.e.holdAfter > 0 {
			s.e.holdAfter--
		} else {
			s.e.held = st.Thread
		}
	}
	if s.e.held.Defined() && st.Thread.Equals(s.e.held) {
		s.refuse = true
	}
	s.e.mu.Unlock()
	return s.Store.(store.Conditional).Step(st)
}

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
	iw, err := wallet.NewCompletedProtoWallet(ik)
	if err != nil {
		t.Fatal(err)
	}
	wire := substrates.NewWalletWireProcessor(iw)
	answer := func(ctx context.Context, _ string, frame []byte, _ func(int) ([]byte, error)) ([]byte, error) {
		s.mu.Lock()
		reply := s.reply
		s.mu.Unlock()
		if reply != nil && len(frame) > 0 && frame[0] == 11 {
			return reply, nil
		}
		out, err := wire.TransmitToWallet(ctx, frame)
		if err != nil {
			t.Errorf("the wallet: %v", err)
		}
		return out, nil
	}
	p, err := pool.New(pool.Config{Engine: e, Store: s, Size: 2, Wallet: answer})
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

// signingThread: a signing thread of instance "a" (/sign-nowait: go-sdk's createSignature frame)
// whose step is held (holdStep: the third step written after arming — after /sign-nowait's COMMIT and
// its handler's step, each the due service's call in turn), and the release that lets the due
// service land it.
func signingThread(t *testing.T, f *Front, fs *failing, ik *ec.PrivateKey) (cid.Cid, func()) {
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
	release := fs.holdStep(2)
	cm := commitRecord(t, f, signedRecord(t, stranger, ik, "/sign-nowait", c.frame))
	th, _ := cm["thread"].(cid.Cid)
	until(t, "/sign-nowait answered", func() bool { return answerOn(t, f, th)["answer"] != nil })
	ans, _ := answerOn(t, f, th)["answer"].(map[string]any)
	body, _ := ans["body"].([]byte)
	m, err := dagcbor.Map(body)
	st, _ := m["thread"].(cid.Cid)
	until(t, "the signing step held", func() bool { return fs.heldThread().Defined() })
	if err != nil || !st.Defined() || !fs.heldThread().Equals(st) {
		t.Fatalf("/sign-nowait: %v; held %s", m, fs.heldThread())
	}
	return st, release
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
			f, fs, ik := waitFrontOn(t, b)
			ctx := context.Background()
			// Committed waiting on a signing thread; then woken and finished when its step lands (its
			// fact saved, handed over with no waiter); only then the waiter.
			st, release := signingThread(t, f, fs, ik)
			cm := commitRecord(t, f, awaiting(t, ik, st))
			thread, _ := cm["thread"].(cid.Cid)
			if cm["state"] != "waiting" || !thread.Defined() {
				t.Fatalf("%v", cm)
			}
			release()
			until(t, "the request's thread finished", func() bool { return answerOn(t, f, thread)["answer"] != nil })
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
			// A waiter registered first: woken when the fact's save is told, when the signing step lands.
			st2, release2 := signingThread(t, f, fs, ik)
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() { done <- serveRecord(f, awaiting(t, ik, st2)) }()
			deadline := time.Now().Add(10 * time.Second)
			for f.Waiting() == 0 && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if f.Waiting() != 1 {
				t.Fatal("the request is not waiting")
			}
			release2()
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
	f, fs, ik := waitFrontOn(t, b)
	if sv := f.Service(); sv.Durable || len(sv.Patterns) != 1 || sv.Patterns[0] != (tell.Pattern{Prefix: ThreadFacts}) {
		t.Fatalf("%+v", sv)
	}
	st, release := signingThread(t, f, fs, ik)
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
	woken := func(ch chan struct{}, d time.Duration) bool {
		select {
		case <-ch:
			return true
		case <-time.After(d):
			return false
		}
	}
	release() // the due service lands the signing step: wakes /awaitthread with its thread's fact
	if !woken(ch, 15*time.Second) || woken(cho, 200*time.Millisecond) || woken(cht, 200*time.Millisecond) || f.Waiting() != 2 {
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
			f, fs, ik := waitFrontOn(t, b)
			st, release := signingThread(t, f, fs, ik)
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
			release()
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

// A refusal is an answer the kernel made (D-11): its status, its type and its JSON body's bytes are
// the kernel's, written unchanged — a signed request from a key that holds no root (403), an unsigned
// one to a row that names a role (401), a path with no row (404, no code left out).
func TestRefusalBodyFromKernel(t *testing.T) {
	f, ik := waitFront(t, enginetest.Backends()[0])
	stranger, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		w    *httptest.ResponseRecorder
		code int
		body string
	}{
		{serveRecord(f, signedRecord(t, stranger, ik, "/rooted", nil)), 403, `{"status":"error","code":"ERR_FORBIDDEN","description":"/rooted names role root, which the sender does not hold"}`},
		{serve(f, "/rooted"), 401, `{"status":"error","code":"ERR_UNAUTHORIZED","description":"/rooted names role root: the request names no proven sender (sign it)"}`},
		{serve(f, "/nowhere"), 404, `{"status":"error","code":"ERR_NOT_FOUND","description":"no row for this path"}`},
	} {
		if c.w.Code != c.code || c.w.Body.String() != c.body || c.w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%d %q %q", c.w.Code, c.w.Header().Get("Content-Type"), c.w.Body)
		}
	}
}
