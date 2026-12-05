package host

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/testsupport/apptest"
)

// noChain: what a request whose check asks the chain gets on a host with no chain node — the
// kernel's refusal (kernel-zig/src/scheduler.zig:861) carrying the pool's answer for a host with
// no chain peer (gohost/kernel/peer.go:51), as given.
const noChain = "check chain.beef: the chain service failed: this host answers no chain"

// logBuf: a logger whose text lines the test reads.
type logBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func (l *logBuf) logger() *slog.Logger { return slog.New(slog.NewTextHandler(l, nil)) }

// tipOf: h's log tip.
func (v *env) tipOf(h string) any {
	v.t.Helper()
	var tip any
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		tip = okv(v.t)(c.Op("tip", nil))
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return tip
}

// refusedNoChain: the kernel's 500 for a check that asks the chain on a host with none.
func refusedNoChain(t testing.TB, r reply) {
	t.Helper()
	wantErr(t, r, 500, "ERR_CHECK")
	if _, _, d := hostErr(t, r); d != noChain {
		t.Fatalf("%s", r)
	}
}

// A host with no chain node starts on a fresh home with no node image, makes no chain service and
// no delivery, and serves a test-app instance: a read, a READY and its commit, a waiting thread
// answered by the `answered` notice. It stops, starts again on the same home and serves again.
func TestNoNode(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		lb := &logBuf{}
		v := newEnv(t, b, opt{noNode: true, answerWait: 20 * time.Second, log: lb.logger()})
		if v.h.Chain() != nil || v.h.Deliver() != nil {
			t.Fatal("a node-less host made a chain service or delivery")
		}
		if !strings.Contains(lb.String(), "no chain node") {
			t.Fatalf("%s", lb)
		}
		if _, ok, _ := v.h.Maker().Get("chain"); ok {
			t.Fatal("a node was made")
		}
		v.app("app", true)
		serve := func() {
			r := v.get("/@app/read")
			if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["read"] != "/read" {
				t.Fatalf("%s", r)
			}
			r = v.post("/@app/ping", []byte("hi"))
			if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["path"] != "/ping" {
				t.Fatalf("%s", r)
			}
		}
		serve()
		got := make(chan reply, 1)
		go func() { r, _ := v.do(context.Background(), "POST", "/@app/await", nil, nil); got <- r }()
		time.Sleep(500 * time.Millisecond)
		if r := v.post("/@app/ping", nil); r.status != 200 {
			t.Fatal(r)
		}
		select {
		case r := <-got:
			if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["woke"] == nil {
				t.Fatalf("%s", r)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("the awaiting request was not answered")
		}
		v.stop()
		v.start()
		if v.h.Chain() != nil {
			t.Fatal("a chain service after the restart")
		}
		serve()
	})
}

// On a node-less host a request whose check asks the chain gets the kernel's refusal as given, and
// nothing is written in the instance.
func TestNoNodeChainRefused(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{noNode: true})
		v.app("app", true)
		tip := v.tipOf("app")
		refusedNoChain(t, v.post("/@app/submit", []byte("a beef")))
		refusedNoChain(t, v.post("/@app/submit-ans", []byte("a beef")))
		if now := v.tipOf("app"); !now.(cid.Cid).Equals(tip.(cid.Cid)) {
			t.Fatalf("the refusals wrote: %v → %v", tip, now)
		}
		if v.h.Front().Waiting() != 0 {
			t.Fatal("a waiter left")
		}
	})
}

// The real overlay on a node-less host, made over the admin socket: its read rows answer; a
// submission (its own check passes, then chain.beef) gets the kernel's refusal as given.
func TestNoNodeOverlay(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{noNode: true})
		if _, err := adminPost(v.h.Socket(), "ov", image(t, apptest.Overlay(t))); err != nil {
			t.Fatal(err)
		}
		setUpDemo(t, v.h, "ov")
		if r := v.get("/@ov/overlay/listTopicManagers"); r.status != 200 || !has(r.body, "tm_demo") {
			t.Fatalf("%s", r)
		}
		f := v.chain.Fund(1)
		v.chain.Mine(f) // its header goes nowhere: this host has no node to hear it
		refusedNoChain(t, v.post("/@ov/overlay/submit", tokenOf(t, v, f, 0, 1)))
	})
}

// A node added later: a node-less home with a test-app instance and an overlay made before the
// node; a start with the node image makes the node, and both instances' submissions then work,
// each event delivered exactly once; a further start with no image keeps the node.
func TestNodeAddedLater(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		chainImg := image(t, apptest.Chain(t))
		v := newEnv(t, b, opt{noNode: true})
		v.app("app", true)
		v.overlay("ov")
		refusedNoChain(t, v.post("/@app/submit", []byte("a beef")))
		v.stop()
		v.cfg.NodeImage = chainImg
		v.start()
		if in, ok, err := v.h.Maker().Get("chain"); err != nil || !ok || !in.OwnChain {
			t.Fatalf("the node: %v %v %+v", ok, err, in)
		}
		if v.h.Chain() == nil || v.h.Deliver() == nil {
			t.Fatal("no chain service or delivery with the node")
		}
		r := v.post("/@app/submit", v.spend())
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["txids"] == nil {
			t.Fatalf("%s", r)
		}
		r = v.post("/@app/submit-ans", v.spend())
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["read"] != "/read" {
			t.Fatalf("%s", r)
		}
		v.exactly("app", "next/svc", 10*time.Second)
		f := v.chain.Fund(1)
		v.headers(v.chain.Mine(f))
		r = v.post("/@ov/overlay/submit", tokenOf(t, v, f, 0, 1))
		if r.status != 200 || !has(r.body, "tm_demo", `"outputsToAdmit":[0]`) {
			t.Fatalf("%s", r)
		}
		v.exactly("ov", "overlay/chain", 10*time.Second)
		v.stop()
		v.cfg.NodeImage = ""
		v.start()
		if v.h.Chain() == nil {
			t.Fatal("the node was not kept")
		}
		r = v.post("/@app/submit-ans", v.spend())
		if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["read"] != "/read" {
			t.Fatalf("%s", r)
		}
		v.exactly("app", "next/svc", 10*time.Second)
	})
}

// The admin create of the node's handle on a running node-less host makes the node's instance (as
// on any host); the running host does not use it (one Info line says so), the next start does.
func TestAdminCreateNode(t *testing.T) {
	chainImg := image(t, apptest.Chain(t))
	lb := &logBuf{}
	v := newEnv(t, wazeroOnly(), opt{noNode: true, log: lb.logger()})
	v.app("app", true)
	out, err := adminPost(v.h.Socket(), "chain", chainImg)
	if err != nil {
		t.Fatal(err)
	}
	var in map[string]any
	if err := json.Unmarshal(out, &in); err != nil || in["handle"] != "chain" || in["own_chain"] != true {
		t.Fatalf("%s", out)
	}
	if !strings.Contains(lb.String(), "the node's instance was made") {
		t.Fatalf("%s", lb)
	}
	refusedNoChain(t, v.post("/@app/submit", []byte("a beef")))
	v.stop()
	v.start()
	if v.h.Chain() == nil {
		t.Fatal("the next start did not wire the node")
	}
	r := v.post("/@app/submit", v.spend())
	if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || m["txids"] == nil {
		t.Fatalf("%s", r)
	}
}
