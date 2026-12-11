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
	"sync/atomic"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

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
	"github.com/shruggr/skein/gohost/testsupport/imagetest"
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
// scripted answer; else the instance's wallet answers). inCommit: run once, inside the next batch's
// Commit before it commits (the test's seam to land another writer's write between a job's view
// pass and its write).
type failing struct {
	store.Engine
	mu         sync.Mutex
	skip, fail int
	holding    bool
	holdAfter  int
	held       cid.Cid
	reply      []byte
	inCommit   func()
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
		in := s.e.inCommit
		s.e.inCommit = nil
		s.e.mu.Unlock()
		if in != nil {
			in()
		}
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
	// The instance: rows waitRows, the app next holding the kernel service `signer`, the test key's
	// identity — made by the {image} arrival.
	next := imagetest.Next(wasm)
	next.Services = []string{"signer"}
	im := imagetest.MustBuild(t, imagetest.Spec{Rows: waitRows, Apps: []imagetest.App{next}, Identity: ik.PubKey().Compressed(), Handle: "a"})
	out, err := p.Image(context.Background(), "a", im.Given, im.Input, time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Wrote {
		if out.Response != nil {
			t.Fatalf("the image: %d %s", out.Response.Status, out.Response.Body)
		}
		t.Fatalf("the image: %+v", out)
	}
	// The image's step ran in its job and ended its thread (kernel-app stage 4: one step).
	if st, _ := threadOn(t, f, threadOfFirstStep(t, f)); !st.Ended {
		t.Fatal("the image's step did not end its thread in its job")
	}
	return f, s, ik
}

// threadOfFirstStep: the thread of instance a's first step (the image's).
func threadOfFirstStep(t *testing.T, f *Front) cid.Cid {
	t.Helper()
	var th cid.Cid
	if err := f.o.Pool.View(context.Background(), "a", func(v store.View) error {
		first, ok, err := store.FirstStep(v)
		if err != nil || !ok {
			t.Fatalf("the first step: %v %v", ok, err)
		}
		th = first.Thread
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return th
}

// threadOn: thread's newest step on a view of a (store.ThreadStep; its zero value: none), and the
// client's answer it ended with (nil: not ended, or no client) — what the old `answer` op answered.
func threadOn(t *testing.T, f *Front, thread cid.Cid) (store.SettledStep, map[string]any) {
	t.Helper()
	var st store.SettledStep
	var ans map[string]any
	if err := f.o.Pool.View(context.Background(), "a", func(v store.View) error {
		var ok bool
		var err error
		st, ok, err = store.ThreadStep(v, thread)
		if err != nil || !ok || !st.Ended || !st.Client.Defined() {
			return err
		}
		ans, err = recordOn(v, st.Client)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return st, ans
}

// answerOn: the client's answer thread ended with (nil: none yet).
func answerOn(t *testing.T, f *Front, thread cid.Cid) map[string]any {
	t.Helper()
	_, ans := threadOn(t, f, thread)
	return ans
}

// recordOn: the record c read from v, decoded.
func recordOn(v store.View, c cid.Cid) (map[string]any, error) {
	b, ok, err := v.Get(c.Bytes())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("no record " + c.String())
	}
	return dagcbor.Map(b)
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

// commitOnly: a request to path as the front makes it (its view pass and its one job:
// pool.Pool.Enter), without the front's wait: what it came to, its admitting step written.
func commitOnly(t *testing.T, f *Front, path string) pool.Entered {
	t.Helper()
	return commitRecord(t, f, Record{Method: "POST", Path: path}.value())
}

// commitRecord: commitOnly of a request record.
func commitRecord(t *testing.T, f *Front, rec map[string]any) pool.Entered {
	t.Helper()
	e, err := f.o.Pool.Enter(context.Background(), "a", arrival(rec, 0), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if !e.Wrote || !e.Thread.Defined() {
		if e.Response != nil {
			t.Fatalf("not committed: %d %s", e.Response.Status, e.Response.Body)
		}
		t.Fatalf("not committed: %+v", e)
	}
	return e
}

// serve: a request to path through the whole front flow (the call, its job, the wait).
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
// whose step is held (holdStep: the third step written after arming — after /sign-nowait's admitting
// step and its handler's step, the due service's call), and the release that lets the due service
// land it.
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
	th := commitRecord(t, f, signedRecord(t, stranger, ik, "/sign-nowait", c.frame)).Thread
	until(t, "/sign-nowait answered", func() bool { return answerOn(t, f, th) != nil })
	body, _ := answerOn(t, f, th)["body"].([]byte)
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

// Stage S2: a request that must wait registers, then reads its thread's answer (its newest step,
// store.ThreadStep: ended, and the client's answer), then waits. A waiter registered AFTER the thread's last step was saved (told to the front's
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
			thread := commitRecord(t, f, awaiting(t, ik, st)).Thread
			if s, _ := threadOn(t, f, thread); s.Ended {
				t.Fatalf("the request's thread ended while its signing thread is held: %+v", s)
			}
			release()
			until(t, "the request's thread finished", func() bool { return answerOn(t, f, thread) != nil })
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
			bt := commitOnly(t, f, "/boom").Thread
			w = httptest.NewRecorder()
			f.await(ctx, ctx, w, "a", bt)
			if w.Code != 500 {
				t.Fatalf("the failed thread's client: %d %s", w.Code, w.Body)
			}
			var fact map[string]any
			if err := f.o.Pool.View(ctx, "a", func(v store.View) error {
				st, ok, err := store.ThreadStep(v, bt)
				if err != nil || !ok {
					return errors.Join(err, errors.New("the failed thread has no step"))
				}
				part, err := recordOn(v, st.Kernel)
				fact = map[string]any{"thread": st.Thread, "part": part}
				return err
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
			if err := f.o.Pool.View(context.Background(), "a", func(v store.View) error {
				rows, err := store.Under(v, ThreadFacts)
				if err != nil {
					t.Fatalf("the thread facts: %v", err)
				}
				by := map[string]int{}
				for _, x := range rows {
					by[x.Name]++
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
	th := commitRecord(t, f, awaiting(t, ik, st)).Thread
	if s, _ := threadOn(t, f, th); s.Ended {
		t.Fatalf("the request's thread ended while its signing thread is held: %+v", s)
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
// waits is not logged again: its call names the thread (plan-ka-stage5 2.2) and the front follows it,
// so both are woken by the one thread's end and answered the same, from the thread's `client`; a copy
// sent after it ended is answered at once.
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
			if err := f.o.Pool.View(context.Background(), "a", func(v store.View) error {
				rows, err := store.Under(v, "kernel/request/")
				if err != nil {
					return err
				}
				n := 0
				for _, x := range rows {
					if strings.Contains(x.Name, "awaitthread-open") {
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

// plan-ka-stage5 7.2-1, the front part (race (b), worked case 2.2): the same unsigned request from two
// front callers at once, BOTH VIEW PASSES DONE BEFORE EITHER WRITE, from two writers that share no
// queue: front 1 over the instance's pool, front 2 over a second pool over the same store (its own
// engine and queue; the store's one report taken by the one tell tool, which tells both fronts and
// the due service). Unlike TestSameRequestFollowsItsThread — where the copy is sent after the first's
// admitting step landed, so its view pass already finds thread T and no job runs — here neither pass
// can see T, and the race is settled at the write: the first's write is refused and its rerun names T.
//
// The interleaving the test fixes:
//  1. caller 1 (front 1): its view pass of /ping finds no T and builds T's admitting step; its job's
//     write is held inside its Commit (failing.inCommit) before the store commits.
//  2. there caller 2 (front 2) is sent the same record: its view pass finds no T either; its job, on
//     the second pool, writes T's admitting step. The hook lets caller 1's Commit go on once that
//     save is told (the tell tool's first `kernel/thread/` fact since).
//  3. caller 1's write is refused (its noted read of `kernel/thread/<T>` found a step now); inside its
//     job it runs again with the same arrival and time: the kernel answers {commit: {thread: T}},
//     nothing written. Reruns 1 on pool 1; none on pool 2.
//  4. T's handler is its own due call, made by the due service (told of T's admitting step; a job on
//     pool 1's queue, after caller 1's): both callers wait for T's ending step and get the same body
//     bytes, its `client` (ThreadStep → Client).
func TestIdenticalUnsignedTwiceAtOnce(t *testing.T) {
	for _, b := range enginetest.Backends() {
		t.Run(b.Name, func(t *testing.T) {
			var second atomic.Pointer[Front]
			var armed atomic.Bool
			landed := make(chan cid.Cid, 1)
			// front 2's service (the one tool tells both fronts), and the first thread fact saved once
			// armed: caller 2's admitting step.
			front2 := tell.Service{Name: "front2", Patterns: []tell.Pattern{{Prefix: ThreadFacts}}, Handle: func(w *tell.Work) {
				if f2 := second.Load(); f2 != nil {
					f2.Service().Handle(w)
					return
				}
				w.Done()
			}}
			saved := tell.Service{Name: "landed", Patterns: []tell.Pattern{{Prefix: ThreadFacts}}, Handle: func(w *tell.Work) {
				for _, fa := range w.Facts {
					if c, err := cid.Decode(strings.TrimPrefix(fa.Name, ThreadFacts)); err == nil && armed.CompareAndSwap(true, false) {
						landed <- c
					}
				}
				w.Done()
			}}
			f1, fs, _ := waitFrontWith(t, b, front2, saved)
			e2, err := kernel.NewEngine(b.New(), kernelwasm.Bytes(), fuelwasm.Bytes())
			if err != nil {
				t.Fatal(err)
			}
			p2, err := pool.New(pool.Config{Engine: e2, Store: fs.Engine, Size: 2}) // the same store, no shared queue
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { p2.Close() })
			f2 := New(Options{Pool: p2, Stopped: func(h string) bool { return h != "a" }, AnswerWait: 20 * time.Second, Log: quietLog()})
			second.Store(f2)
			p1 := f1.o.Pool
			before := p1.Stats().Reruns

			rec := Record{Method: "POST", Path: "/ping", Body: []byte("twice at once")}.value()
			done2 := make(chan *httptest.ResponseRecorder, 1)
			var thread cid.Cid
			fs.mu.Lock()
			fs.inCommit = func() { // inside caller 1's write, its view pass done
				armed.Store(true)
				go func() { done2 <- serveRecord(f2, rec) }()
				select {
				case thread = <-landed:
				case <-time.After(15 * time.Second):
					t.Error("caller 2's admitting step was not saved")
				}
			}
			fs.mu.Unlock()
			w1 := serveRecord(f1, rec)
			var w2 *httptest.ResponseRecorder
			select {
			case w2 = <-done2:
			case <-time.After(15 * time.Second):
				t.Fatal("caller 2 was not answered")
			}
			if !thread.Defined() {
				t.Fatal("no thread landed between caller 1's view pass and its write")
			}
			if n := p1.Stats().Reruns - before; n != 1 {
				t.Fatalf("pool 1: %d reruns, want 1 (caller 1's refused write)", n)
			}
			if n := p2.Stats().Reruns; n != 0 {
				t.Fatalf("pool 2: %d reruns, want 0 (caller 2's write landed)", n)
			}
			// Both answered the same bytes: T's ending step's client.
			ans := answerOn(t, f1, thread)
			body, _ := ans["body"].([]byte)
			if ans == nil || ans["status"] != int64(200) || body == nil {
				t.Fatalf("T's client: %v", ans)
			}
			for i, w := range []*httptest.ResponseRecorder{w1, w2} {
				if w.Code != 200 || !bytes.Equal(w.Body.Bytes(), body) {
					t.Fatalf("caller %d: %d %q, want T's client %q", i+1, w.Code, w.Body, body)
				}
			}
			// One admitting step of T (caller 2's), then its handler's: caller 1 wrote nothing.
			if err := p1.View(context.Background(), "a", func(v store.View) error {
				rows, err := store.Under(v, ThreadFacts+thread.String())
				if err != nil {
					return err
				}
				admitting, steps := 0, 0
				for _, fa := range rows {
					if fa.I != 0 {
						continue
					}
					steps++
					st, err := store.ReadStep(v, fa.Record)
					if err != nil {
						return err
					}
					part, err := recordOn(v, st.Kernel)
					if err != nil {
						return err
					}
					if part["method"] == "kernel.commit" {
						admitting++
					}
				}
				if admitting != 1 || steps != 2 {
					t.Fatalf("T: %d admitting steps of %d, want 1 of 2", admitting, steps)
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
