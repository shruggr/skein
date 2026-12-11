package slice

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/b-open-io/1sat-stack/pkg/arcadeclient"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/broadcaster"

	"github.com/shruggr/skein/gohost/broadcast"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/tell"
	"github.com/shruggr/skein/gohost/testsupport/arctest"
	"github.com/shruggr/skein/gohost/testsupport/fixture"
)

// The host's network side, step N1 (plans/skein-next/plan-host-network.md A, D), on the chain service
// (plan-chain-slice-go.md G5): broadcast and proofs on one host, against a stand-in Arcade
// (testsupport/arctest) over httptest, on regtest, with the chain slice's fixture app txstatus (its
// submit validated and joined by the chain; its subscription delivered by the follower). go-sdk's ARC
// client posts; 1sat-stack's arcadeclient reads the status and the stream; the host's tool tells the
// broadcast service the chain's status facts saved (pending: sent), and the service gives the chain
// proofs and rejections.

const arcToken = "test-callback-token"

// bcOpts: the service's timings in a test.
type bcOpts struct {
	reconcile time.Duration                           // 0 → an hour (only the start's)
	wrap      func(broadcast.Config) broadcast.Config // nil: the config as made
}

// broadcaster: a broadcast.Service over the stand-in, its Service given to the env's Config in place
// of any given before (start the host, then Start it). Closed at the test's end, before the host
// stops.
func (e *env) broadcaster(a *arctest.Arcade, o bcOpts) *broadcast.Service {
	e.t.Helper()
	tok := arcToken
	rec := o.reconcile
	if rec == 0 {
		rec = time.Hour
	}
	c := broadcast.Config{
		Broadcaster: &broadcaster.Arc{ApiUrl: a.API.URL, CallbackToken: &tok, FullStatusUpdates: true, Client: &http.Client{Timeout: 10 * time.Second}},
		Status:      arcadeclient.New(a.API.URL, tok, nil, quiet),
		Events:      arcadeclient.New(a.Events.URL, tok, nil, quiet),
		Retry:       20 * time.Millisecond, MaxRetry: 100 * time.Millisecond,
		Tick: 50 * time.Millisecond, Reconcile: rec, ReconcileAge: time.Nanosecond,
		Log: quiet,
	}
	if o.wrap != nil {
		c = o.wrap(c)
	}
	svc, err := broadcast.New(c)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(svc.Close) // before the host's stop (cleanups run last first)
	var svs []tell.Service // the env's Services, a broadcaster given before replaced (a restart)
	for _, x := range e.cfg.Services {
		if x.Name != broadcast.Name {
			svs = append(svs, x)
		}
	}
	e.cfg.Services = append(svs, svc.Service())
	return svc
}

// startBroadcast: Start on the started host.
func (e *env) startBroadcast(svc *broadcast.Service) {
	e.t.Helper()
	if err := svc.Start(e.h); err != nil {
		e.t.Fatal(err)
	}
}

// tsApp: the chain slice's fixture app txstatus (its etc/ and bin/), copied into a folder of its own.
func tsApp(t testing.TB) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "txstatus")
	for _, sub := range []string{"etc", "bin"} {
		from := filepath.Join(fixture.Txstatus(), sub)
		ents, err := os.ReadDir(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(app, sub), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, x := range ents {
			b, err := os.ReadFile(filepath.Join(from, x.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(app, sub, x.Name()), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	return app
}

// tsEnv: the env with the fixture app as the instances' app, not started.
func tsEnv(t *testing.T, b enginetest.Backend) *env {
	return prepare(t, b, opts{app: tsApp})
}

// send: POST /@ts/txstatus/submit with tx's BEEF; answered {txid}.
func (e *env) send(tx *transaction.Transaction) {
	e.t.Helper()
	r := e.post("/@ts/txstatus/submit", e.beef(tx))
	if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["txid"] != hexID(tx) {
		e.t.Fatalf("submit: %s", r)
	}
}

// chainFact: the chain's latest status fact of tx (nil: not held).
func (e *env) chainFact(tx *transaction.Transaction) map[string]any {
	e.t.Helper()
	r, err := e.h.Chain().Status(context.Background(), *tx.TxID())
	if err != nil {
		e.t.Fatal(err)
	}
	if r == nil {
		return nil
	}
	return r.Fields
}

// status: the chain's status of tx ("" none) and its height.
func (e *env) status(tx *transaction.Transaction) (string, int64) {
	e.t.Helper()
	f := e.chainFact(tx)
	s, _ := f["status"].(string)
	h, _ := f["height"].(int64)
	return s, h
}

func (e *env) waitStatus(tx *transaction.Transaction, want string, height int64) {
	e.t.Helper()
	eventually(e.t, time.Minute, "chain/tx/"+hexID(tx)+" "+want, func() bool {
		s, h := e.status(tx)
		return s == want && (height == 0 || h == height)
	})
}

// recorded: what the instance ts recorded of tx (GET /txstatus/tx/<hex>): {txid, submitted, status,
// height}.
func (e *env) recorded(tx *transaction.Transaction) map[string]any {
	e.t.Helper()
	m, _ := dagcbor.Map(e.get("/@ts/txstatus/tx/" + hexID(tx)).body)
	return m
}

// waitRecorded: the instance's record of tx reaches status want (the status it follows,
// kernel/chain/tx/<txid>, delivered by the chain status service).
func (e *env) waitRecorded(tx *transaction.Transaction, want string) {
	e.t.Helper()
	eventually(e.t, time.Minute, "ts records "+hexID(tx)+" "+want, func() bool { return e.recorded(tx)["status"] == want })
}

func postsOf(a *arctest.Arcade, tx *transaction.Transaction) []arctest.Post {
	return a.PostsOf(hexID(tx))
}

// plan-facts-index step 4: MINED before its block's header — the proof is offered to the chain once
// and taken (recorded under its root: `chain/proven/<txid>/<root>`), the status stays pending and the
// instance's record with it; the header run then states it mined, and the chain status service
// delivers it: the instance takes it (its proof checked by the kernel) and its handler hears it.
func TestBroadcastMinedBeforeHeader(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{reconcile: time.Hour})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ts")
		f := e.fund(4) // height 1
		tk := e.plain(f, 0)
		e.send(tk)
		eventually(t, time.Minute, "posted", func() bool { return len(postsOf(a, tk)) > 0 })
		e.waitStatus(tk, "pending", 0)
		e.waitRecorded(tk, "pending")

		h2 := e.mine(tk) // height 2, its header not taken yet
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 2, "")
		proven := func() int {
			return len(e.eventsOf("ts", map[string]any{"source": "chain", "prefix": "chain/proven/" + hexID(tk) + "/", "latest": true}))
		}
		eventually(t, time.Minute, "the proof taken at the chain", func() bool { return proven() == 1 })
		time.Sleep(300 * time.Millisecond)
		if s, _ := e.status(tk); s != "pending" {
			t.Fatalf("before its header: %q", s)
		}
		if r := e.recorded(tk); r["status"] != "pending" {
			t.Fatalf("the instance before the header: %v", r)
		}

		e.headers(h2)
		e.waitStatus(tk, "mined", 2)
		e.waitRecorded(tk, "mined")
		// The handler that hears the follow fact runs in a due call of its own, after the fact's
		// version lands: nothing orders it before this read, so it is waited for.
		eventually(t, time.Minute, "the instance's handler heard mined", func() bool { return e.recorded(tk)["heard"] == "mined" })
		if n := len(postsOf(a, tk)); n != 1 {
			t.Fatalf("posted %d times", n)
		}
		eventually(t, time.Minute, "nothing queued once mined", func() bool { return len(svc.Queued()) == 0 })
	})
}

// N1: a transaction submitted is sent once, in Extended Format, a parent before its child; MINED
// brings the proof and the instance hears it (its subscription pinged); a proof before its header is
// taken at once and mined in the header step; a stream event lost is caught by the periodic reconcile.
func TestBroadcastMined(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{reconcile: 300 * time.Millisecond})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ts")
		f := e.fund(4) // height 1
		tk := e.plain(f, 0)
		t2 := e.child(tk) // tk and t2 new in one BEEF
		e.send(t2)
		eventually(t, time.Minute, "both posted", func() bool { return len(postsOf(a, tk)) > 0 && len(postsOf(a, t2)) > 0 })
		ps := a.Posts()
		var order []string
		for _, p := range ps {
			if !p.EF || p.Token != arcToken || p.Code != http.StatusAccepted {
				t.Fatalf("a post: EF %v token %q code %d", p.EF, p.Token, p.Code)
			}
			order = append(order, p.Txid)
		}
		if slices.Index(order, hexID(tk)) > slices.Index(order, hexID(t2)) {
			t.Fatalf("the child was posted before its parent: %v", order)
		}
		if s, _ := e.status(tk); s != "pending" {
			t.Fatalf("tk at the chain: %q", s)
		}

		// MINED with its block's header held: the proof is the chain's.
		e.headers(e.mine(tk)) // height 2
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 2, "")
		e.waitStatus(tk, "mined", 2)

		// MINED before its header (plan-facts-index step 4): offered once and taken — recorded by its
		// root at the chain; mined in the header step that brings the header; the instance hears it.
		h3 := e.mine(t2) // height 3, not taken yet
		a.Mined(hexID(t2), t2.MerklePath.Bytes(), 3, "")
		time.Sleep(200 * time.Millisecond)
		if s, _ := e.status(t2); s != "pending" {
			t.Fatalf("t2 before its header: %q", s)
		}
		e.headers(h3)
		e.waitStatus(t2, "mined", 3)
		e.waitRecorded(t2, "mined")
		eventually(t, time.Minute, "nothing queued", func() bool { return len(svc.Queued()) == 0 })

		// A lost stream event: the reconcile asks and takes it.
		t3 := e.plain(f, 1)
		e.send(t3)
		eventually(t, time.Minute, "t3 posted", func() bool { return len(postsOf(a, t3)) > 0 })
		e.headers(e.mine(t3)) // height 4
		a.Drop(1)
		a.Mined(hexID(t3), t3.MerklePath.Bytes(), 4, "")
		e.waitStatus(t3, "mined", 4)

		// Sent once each, whatever the reconciles asked.
		time.Sleep(500 * time.Millisecond)
		for _, tx := range []*transaction.Transaction{tk, t2, t3} {
			if n := len(postsOf(a, tx)); n != 1 {
				t.Fatalf("%s posted %d times", hexID(tx), n)
			}
		}
	})
}

// N1: REJECTED by the broadcaster is the chain's Reject (the broadcaster's word, in-process): the
// chain records the rejection and its word, and the instance hears it; a "retry later" answer is
// posted again and never rejected; a rejection of a proven transaction changes nothing.
func TestBroadcastRejected(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ts")
		f := e.fund(4)

		// Invalid at the broadcaster: 400 (ARC 461), REJECTED on its stream → the attestation.
		bad := e.plain(f, 0)
		a.Answer(hexID(bad), arctest.Invalid)
		e.send(bad)
		e.waitStatus(bad, "rejected", 0)
		if r := e.chainFact(bad); r["reason"] != "REJECTED" {
			t.Fatalf("the rejected fact: %v", r)
		}
		e.waitRecorded(bad, "rejected")

		// Not final yet (ARC 476, nothing stored at the broadcaster): retried, never attested.
		nf := e.plain(f, 1)
		a.Answer(hexID(nf), arctest.NotFinal)
		e.send(nf)
		eventually(t, time.Minute, "posted three times", func() bool { return len(postsOf(a, nf)) >= 3 })
		// Then busy (503): retried too.
		a.Answer(hexID(nf), arctest.Busy)
		n := len(postsOf(a, nf))
		eventually(t, time.Minute, "posted again while busy", func() bool { return len(postsOf(a, nf)) >= n+2 })
		if s, _ := e.status(nf); s != "pending" {
			t.Fatalf("a retry-later transaction: %q", s)
		}
		a.Answer(hexID(nf), arctest.Accept)
		eventually(t, time.Minute, "taken at last", func() bool {
			ps := postsOf(a, nf)
			return ps[len(ps)-1].Code == http.StatusAccepted
		})
		n = len(postsOf(a, nf))
		time.Sleep(300 * time.Millisecond)
		if len(postsOf(a, nf)) != n {
			t.Fatal("posted again after it was taken")
		}

		// A proven transaction: a rejection changes nothing.
		pv := e.plain(f, 2)
		e.send(pv)
		eventually(t, time.Minute, "pv posted", func() bool { return len(postsOf(a, pv)) > 0 }) // MINED below is set over its post's status
		e.headers(e.mine(pv))
		a.Mined(hexID(pv), pv.MerklePath.Bytes(), e.c.Height(), "")
		e.waitStatus(pv, "mined", 0)
		if err := svc.Take(context.Background(), broadcast.Status{Txid: hexID(pv), TxStatus: "REJECTED"}); err != nil {
			t.Fatal(err)
		}
		if s, _ := e.status(pv); s != "mined" {
			t.Fatalf("a proven transaction after a rejection: %q", s)
		}
	})
}

// N1 (plan-host-events.md 5.5): a stop between the chain's record and the send loses nothing (the
// pending transaction is in the broadcaster's own list, written before its save was marked done; the
// next start reads that list, not every transaction the chain holds); a restart sends nothing twice
// (the start's reconcile finds it taken); MINED after the restart is still taken.
func TestBroadcastRestart(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		first := e.broadcaster(a, bcOpts{}) // given to the host, never started: the chain records, nothing is sent
		e.start()
		e.overlays("ts")
		f := e.fund(4)
		tk := e.plain(f, 0)
		e.send(tk)
		time.Sleep(200 * time.Millisecond)
		if n := len(a.Posts()); n != 0 {
			t.Fatalf("posted with no service started: %d", n)
		}
		first.Close()
		e.stop()

		second := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(second)
		eventually(t, time.Minute, "sent after the start", func() bool { return len(postsOf(a, tk)) == 1 })
		eventually(t, time.Minute, "taken", func() bool { return a.StatusOf(hexID(tk)) != nil })
		time.Sleep(200 * time.Millisecond)
		second.Close()
		e.stop()

		third := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(third)
		if q := third.Queued(); len(q) != 1 || q[0] != hexID(tk) {
			t.Fatalf("the queue after a restart: %v", q)
		}
		noQueueRecords(e)
		time.Sleep(500 * time.Millisecond)
		if n := len(postsOf(a, tk)); n != 1 {
			t.Fatalf("posted %d times across the restarts", n)
		}
		e.headers(e.mine(tk))
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), e.c.Height(), "")
		e.waitStatus(tk, "mined", int64(e.c.Height()))
		e.waitRecorded(tk, "mined")
		eventually(t, time.Minute, "the queue empty", func() bool { return len(third.Queued()) == 0 })
		eventually(t, time.Minute, "the list empty", func() bool { return len(listed(e)) == 0 })

		// A repeat (plan 6h-1): the service's progress set back to the index's start, every chain save
		// told again at the next start — pending, then mined: nothing posted again, the list and the
		// queue empty once its catch-up is done.
		if err := e.h.Store().PutRecords(store.KV{Key: []byte("h" + broadcast.Name + "\x00p"), Value: make([]byte, 8)}); err != nil {
			t.Fatal(err)
		}
		third.Close()
		e.stop()
		fourth := e.broadcaster(a, bcOpts{})
		e.start()
		low := e.h.Store().Low()
		eventually(t, time.Minute, "the catch-up done", func() bool { return e.h.Tool().Progress(broadcast.Name) >= low })
		e.startBroadcast(fourth)
		time.Sleep(500 * time.Millisecond)
		if n := len(postsOf(a, tk)); n != 1 || len(fourth.Queued()) != 0 || len(listed(e)) != 0 {
			t.Fatalf("after a repeat: posted %d times, queued %v, listed %v", n, fourth.Queued(), listed(e))
		}
	})
}

// F1 (BUILD-pool-services): a reconcile asks the status of a row whose first post is in flight. Made
// to happen every time: the post of tk waits (at most a second) until the broadcaster has been asked
// of tk (the periodic reconcile, every 50 ms) and has answered "no record"; that answer is handed back
// to the service only once the post has been taken. The row is posted once: a "no record" that may
// predate the post does not send it again. (Follow-up C: the start's hand-over is asked before it is
// posted, so the race is made by the periodic reconcile of a row queued after the start.)
func TestBroadcastAskDuringPost(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		r := &askRace{asked: make(chan struct{})}
		second := e.broadcaster(a, bcOpts{wrap: r.wrap, reconcile: 50 * time.Millisecond})
		r.svc = second
		e.start()
		e.startBroadcast(second)
		e.overlays("ts")
		f := e.fund(4)
		tk := e.plain(f, 0)
		r.setTxid(hexID(tk))
		e.send(tk)
		eventually(t, time.Minute, "posted and taken", func() bool { return len(postsOf(a, tk)) >= 1 && a.StatusOf(hexID(tk)) != nil })
		time.Sleep(500 * time.Millisecond)
		if n := len(postsOf(a, tk)); n != 1 {
			t.Fatalf("posted %d times (asked during the post: %v)", n, r.wasAsked())
		}
	})
}

// askRace: the broadcaster and status source of a service, wrapped so that a status asked of txid
// while its post is held answers "no record" after the post was taken.
type askRace struct {
	mu    sync.Mutex
	txid  string
	svc   *broadcast.Service
	asked chan struct{}
	once  sync.Once
	b     transaction.Broadcaster
	s     broadcast.StatusSource
}

func (r *askRace) wrap(c broadcast.Config) broadcast.Config {
	r.b, r.s = c.Broadcaster, c.Status
	c.Broadcaster, c.Status = raceBroadcaster{r}, raceStatus{r}
	return c
}

func (r *askRace) setTxid(t string) { r.mu.Lock(); r.txid = t; r.mu.Unlock() }

func (r *askRace) is(t string) bool { r.mu.Lock(); defer r.mu.Unlock(); return t == r.txid }

func (r *askRace) wasAsked() bool {
	select {
	case <-r.asked:
		return true
	default:
		return false
	}
}

type raceBroadcaster struct{ r *askRace }

func (b raceBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.BroadcastCtx(context.Background(), tx)
}

func (b raceBroadcaster) BroadcastCtx(ctx context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	if b.r.is(tx.TxID().String()) {
		select {
		case <-b.r.asked:
		case <-time.After(time.Second):
		}
	}
	return b.r.b.BroadcastCtx(ctx, tx)
}

type raceStatus struct{ r *askRace }

func (s raceStatus) GetStatus(ctx context.Context, txid string) (*arcadeclient.TransactionStatus, error) {
	st, err := s.r.s.GetStatus(ctx, txid)
	if !s.r.is(txid) || st != nil || err != nil {
		return st, err
	}
	first := false
	s.r.once.Do(func() { first = true; close(s.r.asked) })
	if first {
		wctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		s.r.svc.WaitTaken(wctx, txid) // the post held above is sent now and taken
	}
	return nil, nil
}

// noQueueRecords: the host store holds no 'q' record (the broadcaster's stored queue is gone,
// plan-host-cleanups.md follow-up C).
// listed: the broadcaster's own list (its rows' txids, in key order).
func listed(e *env) []string {
	e.t.Helper()
	var out []string
	if err := e.h.Tool().List(broadcast.Name).Scan(func(k, _ []byte) error { out = append(out, string(k)); return nil }); err != nil {
		e.t.Fatal(err)
	}
	return out
}

func noQueueRecords(e *env) {
	e.t.Helper()
	n := 0
	if err := e.h.Store().ScanRecords([]byte{'q'}, func(k, v []byte) error { n++; return nil }); err != nil {
		e.t.Fatal(err)
	}
	if n != 0 {
		e.t.Fatalf("%d 'q' records in the host store", n)
	}
}

// Follow-up C and plan-host-events.md 5.5: three transactions sent, one mined and settled; the
// service's own list (host records, tell.List) holds exactly the two pending ones; after a restart
// against a broadcaster that lost them, the service holds exactly those (read from its list, not from
// every transaction the chain holds), asks for them and posts them; no 'q' record is ever written.
func TestBroadcastQueueFromChain(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		first := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(first)
		e.overlays("ts")
		f := e.fund(4)
		txs := []*transaction.Transaction{e.plain(f, 0), e.plain(f, 1), e.plain(f, 2)}
		for _, tx := range txs {
			e.send(tx)
		}
		for _, tx := range txs {
			eventually(t, time.Minute, "taken", func() bool { return a.StatusOf(hexID(tx)) != nil })
		}
		noQueueRecords(e)
		e.headers(e.mine(txs[0]))
		a.Mined(hexID(txs[0]), txs[0].MerklePath.Bytes(), e.c.Height(), "")
		e.waitStatus(txs[0], "mined", int64(e.c.Height()))
		eventually(t, time.Minute, "the mined one settled", func() bool { return len(first.Queued()) == 2 })
		eventually(t, time.Minute, "the list holds the two pending", func() bool { return len(listed(e)) == 2 })
		noQueueRecords(e)
		first.Close()
		e.stop()

		lost := arctest.New(t) // a broadcaster with no record of them
		second := e.broadcaster(lost, bcOpts{})
		e.start()
		e.startBroadcast(second)
		var want []string
		for _, tx := range txs[1:] {
			if s, _ := e.status(tx); s != "pending" {
				t.Fatalf("%s: the chain says %q", hexID(tx), s)
			}
			want = append(want, hexID(tx))
		}
		got := second.Queued()
		sort.Strings(got)
		sort.Strings(want)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("the queue after a restart: %v, want the chain's pending %v", got, want)
		}
		if l := listed(e); strings.Join(l, ",") != strings.Join(want, ",") {
			t.Fatalf("the list after a restart: %v, want %v", l, want)
		}
		for _, tx := range txs[1:] {
			eventually(t, time.Minute, "posted after the restart", func() bool { return len(postsOf(lost, tx)) == 1 })
		}
		if n := len(postsOf(lost, txs[0])); n != 0 {
			t.Fatalf("the mined one posted %d times", n)
		}
		noQueueRecords(e)
	})
}

// N1: a reorg turns a proven transaction back (the chain's `pending`, reason reorged: `seen` goes); the
// broadcaster is told it pending again and posts it; the broadcaster's re-anchored MINED proves it again from the new
// block.
func TestBroadcastReorg(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := tsEnv(t, b)
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ts")
		f := e.fund(4) // height 1
		tk := e.plain(f, 0)
		e.send(tk)
		eventually(t, time.Minute, "posted", func() bool { return len(postsOf(a, tk)) == 1 })
		e.headers(e.mine(tk)) // height 2
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 2, "")
		e.waitStatus(tk, "mined", 2)
		eventually(t, time.Minute, "the queue empty", func() bool { return len(svc.Queued()) == 0 })

		// A heavier branch from height 1: tk is mined at height 3 there.
		e.c.Fork(1)
		h2b := e.c.Empty()
		h3b := e.c.Mine(tk)
		e.headersFrom(2, h2b, h3b)
		e.waitStatus(tk, "pending", 0)
		if r := e.chainFact(tk); r["reason"] != "reorged" {
			t.Fatalf("the reorged fact: %v", r)
		}
		eventually(t, time.Minute, "queued and posted again", func() bool { return len(postsOf(a, tk)) == 2 })
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 3, "reorg_reanchor")
		e.waitStatus(tk, "mined", 3)
		e.waitRecorded(tk, "mined")
		eventually(t, time.Minute, "the queue empty", func() bool { return len(svc.Queued()) == 0 })
	})
}
