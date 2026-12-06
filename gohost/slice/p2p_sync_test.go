//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

import (
	"bytes"
	"context"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"

	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/p2p"
)

// The host's network side, step N3 (plans/skein-next/plan-host-network.md, "ADDENDUM 2026-12-04: N3 as
// settled"): a host acts on a peer's announced topic state — it sees that the peer's state differs from
// its own and fetches what it lacks through the overlay's sync frames. One mechanism for a host that
// joined late, was stopped, or missed an announcement.

// testNet: hosts of one test on ONE regtest chain; every header made is given to every running host, a
// host added or started later is given the ones it lacks.
type testNet struct {
	t     *testing.T
	b     enginetest.Backend
	hosts []*netHost
	raws  [][]byte
	fed   map[*netHost]int
}

func newNet(t *testing.T, b enginetest.Backend) *testNet {
	return &testNet{t: t, b: b, fed: map[*netHost]int{}}
}

// add: one more host, started, its `ov` made and set up (the demo topics registered), the headers given.
func (w *testNet) add() *netHost {
	w.t.Helper()
	e := prepare(w.t, w.b, opts{})
	if len(w.hosts) > 0 {
		e.c, e.tr = w.hosts[0].c, w.hosts[0].tr
	}
	x := &netHost{e, e.peers()}
	e.start()
	w.feed(x)
	e.startPeers(x.p)
	e.overlays("ov")
	w.hosts = append(w.hosts, x)
	return x
}

// feed: the headers x lacks.
func (w *testNet) feed(x *netHost) {
	w.t.Helper()
	if n := w.fed[x]; n < len(w.raws) {
		x.headers(w.raws[n:]...)
		w.fed[x] = len(w.raws)
	}
}

// header: raws made, given to every running host.
func (w *testNet) header(raws ...[]byte) {
	w.t.Helper()
	w.raws = append(w.raws, raws...)
	for _, x := range w.hosts {
		if x.h != nil {
			w.feed(x)
		}
	}
}

// restart: x stopped and started again (a new peers service), its headers caught up.
func (w *testNet) restart(x *netHost, between func()) {
	w.t.Helper()
	x.p.Close()
	x.stop()
	if between != nil {
		between()
	}
	x.p = x.peers()
	x.start()
	w.feed(x)
	x.startPeers(x.p)
}

// fund: a funding transaction of n outputs, mined, its header given to every host.
func (w *testNet) fund(n int) *transaction.Transaction {
	w.t.Helper()
	f := w.hosts[0].c.Fund(n)
	w.header(w.hosts[0].mine(f))
	return f
}

// admit: tx submitted at x and admitted there.
func (w *testNet) admit(x *netHost, tx *transaction.Transaction) {
	w.t.Helper()
	if r := x.submit("ov", x.beef(tx)); r.status != 200 {
		w.t.Fatalf("submit: %s", r)
	}
	eventually(w.t, time.Minute, "admitted", func() bool { return admitted(x.env, tx) })
}

// mined: tx mined in the next block, its header given to every host, its proof offered at x only (the
// other hosts learn it from x).
func (w *testNet) mined(x *netHost, tx *transaction.Transaction) uint32 {
	w.t.Helper()
	w.header(w.hosts[0].mine(tx))
	if _, err := x.h.Chain().OfferProof(context.Background(), chain.Proof{Txid: hexID(tx), Path: tx.MerklePath.Bytes()}); err != nil {
		w.t.Fatal(err)
	}
	h := w.hosts[0].c.Height()
	x.waitStatus(tx, "mined", int64(h))
	return h
}

// state: x's latest tm_demo state fact's record.
func (x *netHost) state() map[string]any {
	r := x.fact("ov", "overlay/topic/state/tm_demo")
	if r == nil {
		return nil
	}
	return r.record
}

// sameState: x's and y's tm_demo states equal — mined history, tail and view (overlay-facts).
func sameState(x, y *netHost) bool {
	a, b := x.state(), y.state()
	if a == nil || b == nil {
		return false
	}
	for _, k := range []string{"mined", "tailDigest", "tailCount", "view"} {
		ab, _ := dagcbor.Encode(a[k])
		bb, _ := dagcbor.Encode(b[k])
		if !bytes.Equal(ab, bb) {
			return false
		}
	}
	return true
}

func (w *testNet) converge(x, y *netHost) {
	w.t.Helper()
	eventually(w.t, 2*time.Minute, "the same tm_demo state", func() bool { return sameState(x, y) })
}

// N3: B registers tm_demo after A has history (two mined heights and a tail) → B catches up to A's state;
// the mined history arrives with its proofs (B's node holds them mined at A's heights) and the tail with
// it.
func TestSyncLateRegister(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		w := newNet(t, b)
		a := w.add()
		f := w.fund(4)
		t1, t2, t3 := a.token(f, 0), a.token(f, 1), a.token(f, 2)
		w.admit(a, t1)
		h1 := w.mined(a, t1)
		w.admit(a, t2)
		h2 := w.mined(a, t2)
		w.admit(a, t3) // the tail
		eventually(t, time.Minute, "a's state has its mined history", func() bool {
			s := a.state()
			m, _ := s["mined"].(map[string]any)
			return m != nil && m["count"] == int64(2)
		})

		bb := w.add() // registers tm_demo now
		link(t, bb, a)
		w.converge(a, bb)
		for _, x := range []struct {
			tx *transaction.Transaction
			h  uint32
		}{{t1, h1}, {t2, h2}} {
			if s, h := bb.status(x.tx); s != "mined" || h != int64(x.h) {
				t.Fatalf("%s at b's node: %s at %d, want mined at %d", hexID(x.tx), s, h, x.h)
			}
			if !admitted(bb.env, x.tx) {
				t.Fatalf("%s not admitted at b", hexID(x.tx))
			}
		}
		if !admitted(bb.env, t3) {
			t.Fatal("the tail not admitted at b")
		}
	})
}

// N3: B stopped while A admits more (mined and unmined) → B catches up after its start.
func TestSyncStoppedAndStarted(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		w := newNet(t, b)
		a, bb := w.add(), w.add()
		link(t, bb, a)
		f := w.fund(4)
		t1, t2 := a.token(f, 0), a.token(f, 1)
		w.restart(bb, func() {
			w.admit(a, t1)
			w.mined(a, t1)
			w.admit(a, t2) // unmined
		})
		link(t, bb, a)
		w.converge(a, bb)
		if !admitted(bb.env, t1) || !admitted(bb.env, t2) {
			t.Fatal("b lacks what a admitted while it was stopped")
		}
	})
}

// N3 (ruling 1): a missed admission — B not connected to A when A admits, so it never hears it — is
// recovered from A's next state announcement once they connect.
func TestSyncMissedAdmission(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		w := newNet(t, b)
		a, bb := w.add(), w.add()
		f := w.fund(4)
		tk := a.token(f, 0)
		w.admit(a, tk)
		time.Sleep(500 * time.Millisecond)
		if v, _ := bb.verdict("ov", tk); v != "" {
			t.Fatalf("b heard it unconnected: %q", v)
		}
		link(t, bb, a)
		eventually(t, time.Minute, "recovered at b", func() bool { return admitted(bb.env, tk) })
		w.converge(a, bb)
	})
}

// N3: A and B, not connected, each admit different transactions mined at different heights → connected,
// both reach the same state, each with the other's history mined at its node.
func TestSyncTwoHalvesConverge(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		w := newNet(t, b)
		a, bb := w.add(), w.add()
		f := w.fund(4)
		ta, tb := a.token(f, 0), bb.token(f, 1)
		w.admit(a, ta)
		ha := w.mined(a, ta)
		w.admit(bb, tb)
		hb := w.mined(bb, tb)
		if sameState(a, bb) {
			t.Fatal("the two halves already equal")
		}
		link(t, bb, a)
		w.converge(a, bb)
		if s, h := bb.status(ta); s != "mined" || h != int64(ha) {
			t.Fatalf("a's half at b: %s %d", s, h)
		}
		if s, h := a.status(tb); s != "mined" || h != int64(hb) {
			t.Fatalf("b's half at a: %s %d", s, h)
		}
	})
}

// N3: a peer announcing a state it cannot back up (a bare libp2p node publishing a signed beat on
// tm_demo-live and serving no sync) does no harm: B tries it once, hands nothing in, its state does not
// move, and the same beat again starts no new attempt.
func TestSyncUnbackedState(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		w := newNet(t, b)
		bb := w.add()
		w.fund(2)
		eventually(t, time.Minute, "b's state", func() bool { return bb.state() != nil })
		before := bb.fact("ov", "overlay/topic/state/tm_demo").place

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fake, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		if err != nil {
			t.Fatal(err)
		}
		defer fake.Close()
		ps, err := pubsub.NewGossipSub(ctx, fake, pubsub.WithMessageSignaturePolicy(pubsub.StrictSign))
		if err != nil {
			t.Fatal(err)
		}
		ai, _ := bb.p.AddrInfo("ov")
		if err := fake.Connect(ctx, ai); err != nil {
			t.Fatal(err)
		}
		topic, err := ps.Join("tm_demo-live")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := topic.Subscribe(); err != nil {
			t.Fatal(err)
		}
		k, _ := ec.NewPrivateKey()
		kw, _ := wallet.NewCompletedProtoWallet(k)
		body := dagcbor.MustEncode(map[string]any{"view": map[string]any{"count": int64(9), "digest": bytes.Repeat([]byte{9}, 32)},
			"mined": map[string]any{"count": int64(50), "total": bytes.Repeat([]byte{7}, 32)}, "tailDigest": bytes.Repeat([]byte{5}, 32)})
		time.Sleep(2 * time.Second) // GossipSub's mesh
		for i := 0; i < 10; i++ {
			frame, err := p2p.BeatFrame(ctx, kw, "tm_demo-live", body, time.Now().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
			if err := topic.Publish(ctx, frame); err != nil {
				t.Fatal(err)
			}
			time.Sleep(200 * time.Millisecond)
		}
		eventually(t, time.Minute, "one attempt", func() bool { return bb.p.SyncAttempts("ov", "tm_demo") >= 1 })
		time.Sleep(time.Second)
		if n := bb.p.SyncAttempts("ov", "tm_demo"); n != 1 {
			t.Fatalf("%d attempts on the same beat", n)
		}
		if got := bb.fact("ov", "overlay/topic/state/tm_demo").place; got != before {
			t.Fatal("b's state moved")
		}
	})
}
