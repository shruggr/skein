package p2p

// GH8-0 gossip (plan-go-host-g3-g5.md section LP): Go nodes (MessageID, StrictSign, no scoring) and the Node host's
// P2PHost (its gossipsub config: StrictSign, its msgIdFn, the library's default peer scoring) on one topic,
// publishing both ways: everything published is received on the other side, both sides compute the SAME message
// ID for every message, and the Node side's score of every Go peer stays ≥ 0 over a sustained exchange.
//
// Two topologies: "pair" — one Go node and the Node node (the plan's case: both in each other's mesh, so no lazy
// gossip flows); "lazy" — three Go nodes whose mesh degree is lowered (D=2, Dlo=1, Dhi=2, test-only), meshed with
// each other before the Node node dials them, so each keeps the Node node out of its mesh and sends it IHAVE
// gossip every heartbeat: the Node node then IWANTs by the Go IDs, which is where IDs that differ break gossip
// promises and cost the Go peers score (P7). The control shows that it does.
//
//   SKEIN_INTEROP_GOSSIP_SECONDS=n    how long each exchange runs (default 30)
//   SKEIN_INTEROP_GOSSIP_CONTROL=1    also run "lazy" with go-libp2p-pubsub's DEFAULT message ID (the negative
//                                     control: the Node side's scores of the Go peers are expected to fall below 0)

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
)

const gossipTopic = "interop-topic"

type goGossip struct {
	h     host.Host
	topic *pubsub.Topic
	mu    sync.Mutex
	got   map[string]string // from|seqno → message ID (hex), every message delivered here (its own too)
	trace *gossipTrace
}

// gossipTrace counts, on one Go node, the lazy gossip it exchanges with the Node node: the IHAVE ids it sends
// it, the IWANT ids it receives (from any peer), and its grafts and prunes of the Node node.
type gossipTrace struct {
	js                                 peer.ID
	mu                                 sync.Mutex
	ihaveToJS, iwantIn, grafts, prunes int
}

func (g *gossipTrace) OnNewOutboundStream(peer.ID, protocol.ID) {}
func (g *gossipTrace) OnClosedOutboundStream(peer.ID)           {}
func (g *gossipTrace) Join(string)                              {}
func (g *gossipTrace) Leave(string)                             {}
func (g *gossipTrace) Graft(p peer.ID, _ string) {
	if p == g.js {
		g.mu.Lock()
		g.grafts++
		g.mu.Unlock()
	}
}
func (g *gossipTrace) Prune(p peer.ID, _ string) {
	if p == g.js {
		g.mu.Lock()
		g.prunes++
		g.mu.Unlock()
	}
}
func (g *gossipTrace) ValidateMessage(*pubsub.Message)                      {}
func (g *gossipTrace) DeliverMessage(*pubsub.Message)                       {}
func (g *gossipTrace) RejectMessage(*pubsub.Message, string)                {}
func (g *gossipTrace) DuplicateMessage(*pubsub.Message)                     {}
func (g *gossipTrace) ThrottlePeer(peer.ID)                                 {}
func (g *gossipTrace) DropRPC(*pubsub.RPC, peer.ID)                         {}
func (g *gossipTrace) UndeliverableMessage(*pubsub.Message)                 {}
func (g *gossipTrace) SendRPCCompleted(*pubsub.RPC, peer.ID, time.Duration) {}
func (g *gossipTrace) RecvRPC(r *pubsub.RPC) {
	n := 0
	for _, w := range r.GetControl().GetIwant() {
		n += len(w.GetMessageIDs())
	}
	g.mu.Lock()
	g.iwantIn += n
	g.mu.Unlock()
}
func (g *gossipTrace) SendRPC(r *pubsub.RPC, p peer.ID) {
	if p != g.js {
		return
	}
	n := 0
	for _, h := range r.GetControl().GetIhave() {
		n += len(h.GetMessageIDs())
	}
	g.mu.Lock()
	g.ihaveToJS += n
	g.mu.Unlock()
}

func gossipDuration() time.Duration {
	if s, err := strconv.Atoi(os.Getenv("SKEIN_INTEROP_GOSSIP_SECONDS")); err == nil && s > 0 {
		return time.Duration(s) * time.Second
	}
	return 30 * time.Second
}

func TestInteropGossipPair(t *testing.T) { runGossip(t, 1, false, true) }
func TestInteropGossipLazy(t *testing.T) { runGossip(t, 3, true, true) }
func TestInteropGossipControl(t *testing.T) {
	if os.Getenv("SKEIN_INTEROP_GOSSIP_CONTROL") == "" {
		t.Skip("the negative control: SKEIN_INTEROP_GOSSIP_CONTROL=1")
	}
	runGossip(t, 3, true, false)
}

func runGossip(t *testing.T, nGo int, lazy, jsIDs bool) {
	js := startJS(t, "--key", jsKeyHex, "--mode", "master", "--handle", "peer", "--topics", gossipTopic)
	jsID := mustDecode(t, js.Hello.NodePeerID)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var gos []*goGossip
	for i := 0; i < nGo; i++ {
		d := sha(fmt.Appendf(nil, "go gossip %d", i))
		k, _ := ec.PrivateKeyFromHex(d)
		g := &goGossip{h: goNode(t, k), got: map[string]string{}}
		g.trace = &gossipTrace{js: jsID}
		opts := []pubsub.Option{pubsub.WithMessageSignaturePolicy(pubsub.StrictSign), pubsub.WithRawTracer(g.trace)}
		if jsIDs {
			opts = append(opts, pubsub.WithMessageIdFn(MessageID))
		}
		if lazy {
			p := pubsub.DefaultGossipSubParams()
			p.D, p.Dlo, p.Dhi, p.Dscore, p.Dout = 2, 1, 2, 1, 0
			opts = append(opts, pubsub.WithGossipSubParams(p))
		}
		ps, err := pubsub.NewGossipSub(ctx, g.h, opts...)
		if err != nil {
			t.Fatal(err)
		}
		if g.topic, err = ps.Join(gossipTopic); err != nil {
			t.Fatal(err)
		}
		sub, err := g.topic.Subscribe()
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				m, err := sub.Next(ctx)
				if err != nil {
					return
				}
				g.mu.Lock()
				g.got[m.GetFrom().String()+"|"+hex.EncodeToString(m.GetSeqno())] = hex.EncodeToString([]byte(m.ID))
				g.mu.Unlock()
			}
		}()
		gos = append(gos, g)
	}
	// The Go nodes connected to each other first; in "lazy" their meshes then fill (D=2 of their 2 Go peers) before
	// the Node node dials them, so each refuses its GRAFT (a full mesh, an inbound peer: PRUNE with backoff) and
	// the Node node gets every Go message by lazy gossip alone (IHAVE → IWANT), by the Go IDs.
	for i, g := range gos {
		for _, o := range gos[:i] {
			if err := g.h.Connect(ctx, peer.AddrInfo{ID: o.h.ID(), Addrs: o.h.Addrs()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if lazy {
		time.Sleep(2500 * time.Millisecond)
	}
	for _, g := range gos {
		js.Do(t, "connect", map[string]any{"peer": g.h.ID().String(), "addrs": []string{g.h.Addrs()[0].String() + "/p2p/" + g.h.ID().String()}})
	}
	// Both sides see each other on the topic.
	deadline := time.Now().Add(20 * time.Second)
	for {
		subs := js.Do(t, "subscribers", map[string]any{"topic": gossipTopic})["peers"].([]any)
		seen := 0
		for _, g := range gos {
			for _, p := range subs {
				if p == g.h.ID().String() {
					seen++
				}
			}
		}
		goSees := 0
		for _, g := range gos {
			for _, p := range g.topic.ListPeers() {
				if p == jsID {
					goSees++
				}
			}
		}
		if seen == nGo && goSees == nGo {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the topic's peers never met: Node sees %d of %d Go peers, %d Go nodes see the Node node", seen, nGo, goSees)
		}
		time.Sleep(200 * time.Millisecond)
	}
	time.Sleep(2 * time.Second) // two heartbeats: the meshes formed

	jsPublished := map[string]string{} // seqno → msgId (hex), the Node side's own
	jsGot := map[string][2]string{}    // from|seqno → {msgId recomputed, the library's event msgId}
	drain := func() {
		for _, m := range js.Do(t, "received", nil)["messages"].([]any) {
			x := m.(map[string]any)
			jsGot[fmt.Sprint(x["from"])+"|"+fmt.Sprint(x["seqno"])] = [2]string{fmt.Sprint(x["msgId"]), fmt.Sprint(x["eventMsgId"])}
		}
	}
	type sample struct {
		at     time.Duration
		scores []float64
		stats  []any
	}
	var samples []sample
	minScore := math.Inf(1)
	score := func(at time.Duration) {
		s := sample{at: at}
		for _, g := range gos {
			r := js.Do(t, "score", map[string]any{"peer": g.h.ID().String()})
			v := r["score"].(float64)
			s.scores = append(s.scores, v)
			s.stats = append(s.stats, r["stats"])
			minScore = math.Min(minScore, v)
		}
		samples = append(samples, s)
	}

	dur := gossipDuration()
	start := time.Now()
	goPublished := 0
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	lastSample := time.Duration(-1)
	for n := 0; time.Since(start) < dur; n++ {
		<-tick.C
		for i, g := range gos {
			if err := g.topic.Publish(ctx, fmt.Appendf(nil, "go %d message %d", i, n)); err != nil {
				t.Fatal(err)
			}
			goPublished++
		}
		r := js.Do(t, "publish", map[string]any{"topic": gossipTopic, "data": base64.StdEncoding.EncodeToString(fmt.Appendf(nil, "js message %d", n))})
		jsPublished[fmt.Sprint(r["seqno"])] = fmt.Sprint(r["msgId"])
		if el := time.Since(start).Truncate(5 * time.Second); el != lastSample {
			lastSample = el
			score(el)
			drain()
		}
	}
	time.Sleep(3 * time.Second) // the last messages arrive
	drain()
	score(time.Since(start).Truncate(time.Second))

	// Everything the Go nodes published reached the Node node, under the same ID on both sides.
	idsEqual, idsDiffer, missing := 0, 0, 0
	for _, g := range gos {
		g.mu.Lock()
		for key, goID := range g.got {
			if key[:len(g.h.ID().String())] != g.h.ID().String() {
				continue // another publisher's
			}
			j, ok := jsGot[key]
			switch {
			case !ok:
				missing++
			case j[0] == goID && j[1] == goID:
				idsEqual++
			default:
				idsDiffer++
				if idsDiffer <= 3 {
					t.Logf("Go→Node %s: Go id %s, Node %s (event %s)", key, goID, j[0], j[1])
				}
			}
		}
		g.mu.Unlock()
	}
	// Everything the Node node published reached every Go node, under the same ID.
	jsEqual, jsDiffer, jsMissing := 0, 0, 0
	for seq, id := range jsPublished {
		for _, g := range gos {
			g.mu.Lock()
			goID, ok := g.got[jsID.String()+"|"+seq]
			g.mu.Unlock()
			switch {
			case !ok:
				jsMissing++
			case goID == id:
				jsEqual++
			default:
				jsDiffer++
			}
		}
	}
	t.Logf("%d Go node(s) (lazy %v, JS ids %v), %v: Go published %d — at the Node node %d same id, %d other id, %d missing; Node published %d — at the Go nodes %d same id, %d other id, %d missing",
		nGo, lazy, jsIDs, dur, goPublished, idsEqual, idsDiffer, missing, len(jsPublished), jsEqual, jsDiffer, jsMissing)
	for _, s := range samples {
		t.Logf("  t=%v the Node side's scores of the Go peers: %v", s.at, s.scores)
	}
	last := samples[len(samples)-1]
	for i, st := range last.stats {
		b := fmt.Sprint(st)
		if len(b) > 400 {
			b = b[:400] + "…"
		}
		t.Logf("  Go peer %d at the end: %s", i, b)
	}
	for i, g := range gos {
		g.trace.mu.Lock()
		t.Logf("  Go node %d: IHAVE ids sent to the Node node %d; IWANT ids received (any peer) %d; grafted the Node node %d times, pruned it %d times",
			i, g.trace.ihaveToJS, g.trace.iwantIn, g.trace.grafts, g.trace.prunes)
		g.trace.mu.Unlock()
	}
	t.Logf("lowest score observed: %v", minScore)

	if !jsIDs {
		if minScore >= 0 {
			t.Errorf("the control (Go's default message ID) did not lower the score: the scoring check would not catch the defect")
		}
		return
	}
	if idsDiffer != 0 || jsDiffer != 0 || missing != 0 || jsMissing != 0 || idsEqual == 0 || jsEqual == 0 {
		t.Errorf("message IDs or delivery differ: Go→Node %d/%d/%d, Node→Go %d/%d/%d", idsEqual, idsDiffer, missing, jsEqual, jsDiffer, jsMissing)
	}
	if minScore < 0 {
		t.Errorf("the Node side scored a Go peer below 0: %v", minScore)
	}
}
