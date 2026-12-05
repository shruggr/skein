package slice

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/b-open-io/1sat-stack/pkg/arcadeclient"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/broadcaster"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/broadcast"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/testsupport/arctest"
)

// The host's network side, step N1 (plans/skein-next/plan-host-network.md A, D): broadcast and proofs
// on one host, against a stand-in Arcade (testsupport/arctest) over httptest, on regtest, with the
// overlay engine's demo topic. go-sdk's ARC client posts; 1sat-stack's arcadeclient reads the status
// and the stream; the broadcast service follows the node's facts.

const arcToken = "test-callback-token"

// bcOpts: the service's timings in a test.
type bcOpts struct {
	reconcile time.Duration                           // 0 → an hour (only the start's)
	wrap      func(broadcast.Config) broadcast.Config // nil: the config as made
}

// broadcaster: a broadcast.Service over the stand-in, given to the env's Config (start the host,
// then Start it). Closed at the test's end, before the host stops.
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
	e.cfg.Broadcaster = svc
	return svc
}

// startBroadcast: Start on the started host.
func (e *env) startBroadcast(svc *broadcast.Service) {
	e.t.Helper()
	if err := svc.Start(e.h); err != nil {
		e.t.Fatal(err)
	}
}

// status: the node's latest fact chain/tx/<tx> ("" none) and its height.
func (e *env) status(tx *transaction.Transaction) (string, int64) {
	e.t.Helper()
	r := e.fact(node, "chain/tx/"+hexID(tx))
	if r == nil {
		return "", 0
	}
	s, _ := r.record["status"].(string)
	h, _ := r.record["height"].(int64)
	return s, h
}

func (e *env) waitStatus(tx *transaction.Transaction, want string, height int64) {
	e.t.Helper()
	eventually(e.t, time.Minute, "chain/tx/"+hexID(tx)+" "+want, func() bool {
		s, h := e.status(tx)
		return s == want && (height == 0 || h == height)
	})
}

// rejectedBy: the senders of the node's /chain/rejected entries naming tx (their signed records'
// `sender`), oldest first.
func (e *env) rejectedBy(tx *transaction.Transaction) [][]byte {
	e.t.Helper()
	var out [][]byte
	for _, x := range e.entriesAfter(node, -1) {
		p := e.payload(node, x)
		if p == nil || p["path"] != "/chain/rejected" {
			continue
		}
		body, _ := p["body"].([]byte)
		if !bytes.Contains(body, []byte(hexID(tx))) {
			continue
		}
		r, _ := e.getRec(node, x.m["request"].(cid.Cid)).(map[string]any)
		sig, _ := r["signature"].(map[string]any)
		from, _ := sig["sender"].([]byte)
		out = append(out, from)
	}
	return out
}

func postsOf(a *arctest.Arcade, tx *transaction.Transaction) []arctest.Post {
	return a.PostsOf(hexID(tx))
}

// plan-facts-index step 4: MINED before its block's header — the proof is offered to the node once and
// taken (one `chain/proof` entry; recorded under its root: `chain/proven/<txid>/<root>`), nothing is
// kept as early, the status stays pending and the watcher hears nothing; the header run then states it
// mined in the header step, and the watcher hears `mined`. Read at the node only (no overlay read).
func TestBroadcastMinedBeforeHeader(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{reconcile: time.Hour})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ov1")
		f := e.fund(4) // height 1
		tk := e.token(f, 0)
		if r := e.submit("ov1", e.beef(tk)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		eventually(t, time.Minute, "posted", func() bool { return len(postsOf(a, tk)) > 0 })
		e.waitStatus(tk, "pending", 0)
		nN, ev0 := e.tipN(node), len(e.nodeEvents("ov1"))

		h2 := e.mine(tk) // height 2, its header not taken yet
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 2, "")
		proven := func() int {
			return len(e.eventsOf(node, map[string]any{"prefix": "chain/proven/" + hexID(tk) + "/", "latest": true}))
		}
		eventually(t, time.Minute, "the proof taken at the node", func() bool { return proven() == 1 })
		time.Sleep(300 * time.Millisecond)
		var proofs int
		for _, x := range e.entriesAfter(node, nN) {
			if x.name() == "chain/proof" {
				proofs++
			}
		}
		if proofs != 1 {
			t.Fatalf("%d chain/proof entries at the node, want 1", proofs)
		}
		if s, _ := e.status(tk); s != "pending" {
			t.Fatalf("before its header: %q", s)
		}
		if got := len(e.nodeEvents("ov1")); got != ev0 {
			t.Fatalf("the watcher heard %d events before the header", got-ev0)
		}

		n2 := e.tipN(node)
		e.headers(h2)
		e.waitStatus(tk, "mined", 2)
		var hdr *entry
		for _, x := range e.entriesAfter(node, n2) {
			if x.name() == "chain/proof" {
				t.Fatal("the proof offered again")
			}
			if x.name() == "chain/headers" {
				x := x
				hdr = &x
			}
		}
		if hdr == nil {
			t.Fatal("no header entry at the node")
		}
		evs := e.nodeEvents("ov1")
		if len(evs) != ev0+1 {
			t.Fatalf("the watcher heard %d events after the header, want 1", len(evs)-ev0)
		}
		ch := evs[len(evs)-1].record["changes"].([]any)
		c0 := ch[0].(map[string]any)
		if len(ch) != 1 || c0["txid"] != hexID(tk) || c0["status"] != "mined" || c0["height"] != int64(2) {
			t.Fatalf("the watcher's changes: %v", ch)
		}
		eventually(t, time.Minute, "nothing queued once mined", func() bool { return len(svc.Queued()) == 0 })
	})
}

// N1: a transaction submitted is sent once, in Extended Format, a parent before its child; MINED
// brings the proof and the instance hears it; a proof before its header is taken at once and mined in
// the header step; a stream event lost is caught by the periodic reconcile.
func TestBroadcastMined(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{reconcile: 300 * time.Millisecond})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ov1")
		f := e.fund(4) // height 1
		tk := e.token(f, 0)
		t2 := e.c.Spend(tk, 0, 800, e.c.DemoLock()) // a token spending tk's token: tk and t2 new in one BEEF
		if r := e.submit("ov1", e.beef(t2)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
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
			t.Fatalf("tk at the node: %q", s)
		}

		// MINED with its block's header held: the proof is the node's; the instance hears it.
		e.headers(e.mine(tk)) // height 2
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 2, "")
		e.waitStatus(tk, "mined", 2)

		// MINED before its header (plan-facts-index step 4): offered once and taken — recorded by its
		// root at the node; mined in the header step that brings the header.
		h3 := e.mine(t2) // height 3, not taken yet
		a.Mined(hexID(t2), t2.MerklePath.Bytes(), 3, "")
		time.Sleep(200 * time.Millisecond)
		if s, _ := e.status(t2); s != "pending" {
			t.Fatalf("t2 before its header: %q", s)
		}
		e.headers(h3)
		e.waitStatus(t2, "mined", 3)
		eventually(t, time.Minute, "nothing queued", func() bool { return len(svc.Queued()) == 0 })
		e.settle("ov1", time.Minute)
		if ad := e.get("/@ov1/overlay/admitted?topic=tm_demo"); !strings.Contains(string(ad.body), hexID(tk)) || !strings.Contains(string(ad.body), hexID(t2)) {
			t.Fatalf("the instance has not placed them: %s", ad)
		}

		// A lost stream event: the reconcile asks and takes it.
		t3 := e.token(f, 1)
		if r := e.submit("ov1", e.beef(t3)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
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

// N1: REJECTED by the broadcaster becomes the host's signed attestation, the node records the
// rejection and whose word it was; a "retry later" answer is posted again and never attested; a
// rejection of a proven transaction changes nothing.
func TestBroadcastRejected(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ov1")
		statusKey := e.h.StatusKey().PubKey().Compressed()
		f := e.fund(4)

		// Invalid at the broadcaster: 400 (ARC 461), REJECTED on its stream → the attestation.
		bad := e.token(f, 0)
		a.Answer(hexID(bad), arctest.Invalid)
		if r := e.submit("ov1", e.beef(bad)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		e.waitStatus(bad, "rejected", 0)
		by := e.rejectedBy(bad)
		if len(by) != 1 || !bytes.Equal(by[0], statusKey) {
			t.Fatalf("the rejection's senders: %x (the status key %x)", by, statusKey)
		}
		if r := e.fact(node, "chain/tx/"+hexID(bad)); r.record["reason"] != "REJECTED" {
			t.Fatalf("the rejected fact: %v", r.record)
		}
		eventually(t, time.Minute, "the instance hears it", func() bool { v, _ := e.verdict("ov1", bad); return v == "rejected" || v == "reverted" })

		// Not final yet (ARC 476, nothing stored at the broadcaster): retried, never attested.
		nf := e.token(f, 1)
		a.Answer(hexID(nf), arctest.NotFinal)
		if r := e.submit("ov1", e.beef(nf)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		eventually(t, time.Minute, "posted three times", func() bool { return len(postsOf(a, nf)) >= 3 })
		// Then busy (503): retried too.
		a.Answer(hexID(nf), arctest.Busy)
		n := len(postsOf(a, nf))
		eventually(t, time.Minute, "posted again while busy", func() bool { return len(postsOf(a, nf)) >= n+2 })
		if s, _ := e.status(nf); s != "pending" || len(e.rejectedBy(nf)) != 0 {
			t.Fatalf("a retry-later transaction: %q, attested %d times", s, len(e.rejectedBy(nf)))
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
		pv := e.token(f, 2)
		if r := e.submit("ov1", e.beef(pv)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		e.headers(e.mine(pv))
		a.Mined(hexID(pv), pv.MerklePath.Bytes(), e.c.Height(), "")
		e.waitStatus(pv, "mined", 0)
		if err := svc.Take(context.Background(), broadcast.Status{Txid: hexID(pv), TxStatus: "REJECTED"}); err != nil {
			t.Fatal(err)
		}
		if by := e.rejectedBy(pv); len(by) != 1 || !bytes.Equal(by[0], statusKey) {
			t.Fatalf("the attestation of a proven transaction was not handed in: %x", by)
		}
		if s, _ := e.status(pv); s != "mined" {
			t.Fatalf("a proven transaction after a rejection: %q", s)
		}
	})
}

// N1: a stop between the node's record and the send loses nothing (the next start's follower reads
// on from its marker and sends it); a restart sends nothing twice (the start's reconcile finds it
// taken); MINED after the restart is still taken.
func TestBroadcastRestart(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		first := e.broadcaster(a, bcOpts{}) // given to the host, never started: the node records, nothing is sent
		e.start()
		e.overlays("ov1")
		f := e.fund(4)
		tk := e.token(f, 0)
		if r := e.submit("ov1", e.beef(tk)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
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
		time.Sleep(500 * time.Millisecond)
		if n := len(postsOf(a, tk)); n != 1 {
			t.Fatalf("posted %d times across the restarts", n)
		}
		e.headers(e.mine(tk))
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), e.c.Height(), "")
		e.waitStatus(tk, "mined", int64(e.c.Height()))
		eventually(t, time.Minute, "the queue empty", func() bool { return len(third.Queued()) == 0 })
	})
}

// F1 (BUILD-pool-services): the start's reconcile asks the status of a row whose first post is in
// flight. Made to happen every time: the post of tk waits (at most a second) until the broadcaster has
// been asked of tk and has answered "no record"; that answer is handed back to the service only once
// the post has been taken. The row is posted once: a "no record" that may predate the post does not
// send it again.
func TestBroadcastAskDuringPost(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		first := e.broadcaster(a, bcOpts{}) // never started: the node records, nothing is sent
		e.start()
		e.overlays("ov1")
		f := e.fund(4)
		tk := e.token(f, 0)
		if r := e.submit("ov1", e.beef(tk)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
		first.Close()
		e.stop()

		r := &askRace{txid: hexID(tk), asked: make(chan struct{})}
		second := e.broadcaster(a, bcOpts{wrap: r.wrap})
		r.svc = second
		e.start()
		e.startBroadcast(second)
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
	if tx.TxID().String() == b.r.txid {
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
	if txid != s.r.txid || st != nil || err != nil {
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

// N1: a reorg turns a proven transaction back (the node's `seen`, reason reorged); the host queues it
// again and posts it; the broadcaster's re-anchored MINED proves it again from the new block.
func TestBroadcastReorg(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := prepare(t, b, opts{})
		a := arctest.New(t)
		svc := e.broadcaster(a, bcOpts{})
		e.start()
		e.startBroadcast(svc)
		e.overlays("ov1")
		f := e.fund(4) // height 1
		tk := e.token(f, 0)
		if r := e.submit("ov1", e.beef(tk)); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}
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
		e.waitStatus(tk, "seen", 0)
		if r := e.fact(node, "chain/tx/"+hexID(tk)); r.record["reason"] != "reorged" {
			t.Fatalf("the reorged fact: %v", r.record)
		}
		eventually(t, time.Minute, "queued and posted again", func() bool { return len(postsOf(a, tk)) == 2 })
		a.Mined(hexID(tk), tk.MerklePath.Bytes(), 3, "reorg_reanchor")
		e.waitStatus(tk, "mined", 3)
		eventually(t, time.Minute, "the queue empty", func() bool { return len(svc.Queued()) == 0 })
	})
}
