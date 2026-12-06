//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/shruggr/skein/gohost/boot"
	"github.com/shruggr/skein/gohost/chain"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/pool"
)

// A STOPPED instance (BUILD-host H5): the host's record, kept across a restart; while stopped the
// instance answers nothing, runs nothing, hears nothing (its events held at the node), is off the
// network; Start puts everything back.

// logPointer: h's `log` pointer read from the store itself (no kernel: a stopped instance runs
// nothing, not even a view).
func (e *env) logPointer(h string) []byte {
	e.t.Helper()
	v, err := e.h.Store().View(h)
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	p, ok, err := v.Pointer("log")
	if err != nil || !ok {
		e.t.Fatalf("%s: no log pointer (%v)", h, err)
	}
	return p
}

// dumpSet: h's log pointer and every index key, as text (the store's own reads).
func (e *env) dumpSet(h string) string {
	e.t.Helper()
	v, err := e.h.Store().View(h)
	if err != nil {
		e.t.Fatal(err)
	}
	defer v.Close()
	var b strings.Builder
	p, _, _ := v.Pointer("log")
	fmt.Fprintf(&b, "log %x\n", p)
	kvs, err := v.Keys([]byte{}, nil, 0, false)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, kv := range kvs {
		fmt.Fprintf(&b, "%x %x\n", kv.Key, kv.Value)
	}
	return b.String()
}

// atHost: GET path at the host name host (the front's first-label rule).
func (e *env) atHost(host, path string) reply {
	e.t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.base+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	req.Host = host
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, body: b}
}

// answersNothing: h is answered as a handle that is no instance here — by path, by host name and
// through ServeRecord — and the pool runs nothing on it.
func (e *env) answersNothing(h string) {
	e.t.Helper()
	want := `"code":"ERR_NO_INSTANCE"`
	for _, r := range []reply{e.get("/@" + h + "/overlay/listTopicManagers"), e.atHost(h+".localhost", "/overlay/listTopicManagers"), e.submit(h, []byte{1})} {
		if r.status != http.StatusNotFound || !strings.Contains(string(r.body), want) {
			e.t.Fatalf("%s stopped answered %s", h, r)
		}
	}
	rw := httptest.NewRecorder()
	e.h.Front().ServeRecord(context.Background(), rw, h, 0, front.Record{Method: http.MethodGet, Path: "/overlay/listTopicManagers"})
	if rw.Code != http.StatusNotFound {
		e.t.Fatalf("%s stopped: ServeRecord answered %d %s", h, rw.Code, rw.Body)
	}
	if err := e.h.Pool().View(context.Background(), h, func(*pool.Call) error { return nil }); !errors.Is(err, pool.ErrStopped) {
		e.t.Fatalf("%s stopped: a view ran (%v)", h, err)
	}
}

// H5: stopped, the instance answers nothing and runs nothing; the transactions it watches are mined
// meanwhile and the node's events for it are held (none delivered, none dropped); the state survives
// a restart of the host; at start every held event is delivered once, in the node's order, and the
// store replays to itself. A second instance is untouched throughout. Stopping an unknown handle or
// the node is an error.
func TestStoppedInstance(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		e := newEnv(t, b, opts{})
		e.overlays("ov1", "ov2")
		ctx := context.Background()
		f := e.fund(3)
		t1, t2 := e.token(f, 0), e.token(f, 1)
		for _, tx := range [][]byte{e.beef(t1), e.beef(t2)} {
			if r := e.submit("ov1", tx); r.status != 200 {
				t.Fatalf("submit: %s", r)
			}
		}
		e.exactly("ov1")
		heard := len(e.doors("ov1"))

		if err := e.h.StopInstance(ctx, "nobody"); !errors.Is(err, boot.ErrNoInstance) {
			t.Fatalf("stop of an unknown handle: %v", err)
		}
		if err := e.h.StartInstance(ctx, "nobody"); !errors.Is(err, boot.ErrNoInstance) {
			t.Fatalf("start of an unknown handle: %v", err)
		}
		if err := e.h.StopInstance(ctx, node); !errors.Is(err, boot.ErrNodeState) {
			t.Fatalf("stop of the node: %v", err)
		}
		if err := e.h.StopInstance(ctx, "ov1"); err != nil {
			t.Fatal(err)
		}
		if err := e.h.StopInstance(ctx, "ov1"); err != nil || !e.h.Stopped("ov1") || e.h.Stopped("ov2") {
			t.Fatalf("stopped twice: %v", err)
		}
		tip := e.logPointer("ov1")
		e.answersNothing("ov1")

		// Both watched transactions mined while it is stopped: the node's events held for it.
		for _, tx := range []*transaction.Transaction{t1, t2} {
			e.headers(e.mine(tx))
			if _, err := e.h.Chain().OfferProof(ctx, chain.Proof{Txid: hexID(tx), Path: tx.MerklePath.Bytes()}); err != nil {
				t.Fatal(err)
			}
			e.waitStatus(tx, "mined", 0)
		}
		eventually(t, time.Minute, "the node's events for ov1", func() bool { return len(e.nodeEvents("ov1")) >= heard+2 })
		time.Sleep(300 * time.Millisecond)
		if !bytes.Equal(e.logPointer("ov1"), tip) {
			t.Fatal("a stopped instance's log moved")
		}
		if r := e.get("/@ov2/overlay/listTopicManagers"); r.status != 200 {
			t.Fatalf("the other instance: %s", r)
		}

		// The state survives a restart.
		e.stop()
		e.start()
		if !e.h.Stopped("ov1") {
			t.Fatal("not stopped after a restart")
		}
		e.answersNothing("ov1")
		if !bytes.Equal(e.logPointer("ov1"), tip) {
			t.Fatal("the restart ran the stopped instance")
		}

		// Start: every held event, once, in the node's order; the store replays to itself.
		if err := e.h.StartInstance(ctx, "ov1"); err != nil {
			t.Fatal(err)
		}
		if err := e.h.StartInstance(ctx, "ov1"); err != nil || e.h.Stopped("ov1") {
			t.Fatalf("started twice: %v", err)
		}
		if r := e.get("/@ov1/overlay/listTopicManagers"); r.status != 200 {
			t.Fatalf("started: %s", r)
		}
		e.exactly("ov1")
		if n := len(e.doors("ov1")); n < heard+2 {
			t.Fatalf("after the start: %d events heard, want %d or more", n, heard+2)
		}
		for _, tx := range []string{hexID(t1), hexID(t2)} {
			if r := e.fact("ov1", "overlay/topic/tx/"+tx); r == nil {
				t.Fatalf("%s: no verdict", tx)
			}
		}
		e.quiet()
		want := e.dumpSet("ov1")
		if err := e.h.Pool().Rebuild(ctx, "ov1"); err != nil {
			t.Fatal(err)
		}
		if got := e.dumpSet("ov1"); got != want {
			t.Fatalf("ov1 does not replay to itself:\n%s\nwant\n%s", got, want)
		}
	})
}

// H5: a stopped instance's topics leave the peer network (no channel, no beat: the other host's
// liveness table loses it) and come back when it is started.
func TestStoppedOffNetwork(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		hs := network(t, b, 2)
		a, bb := hs[0], hs[1]
		link(t, bb, a)
		aPeer, _ := a.p.PeerID("ov")
		aID := a.identity("ov")
		inTable := func() bool {
			for _, l := range bb.p.LiveOn("ov", "tm_demo") {
				if bytes.Equal(l.Sender, aID) {
					return true
				}
			}
			return false
		}
		eventually(t, time.Minute, "a's beat at b", inTable)
		if err := a.h.StopInstance(context.Background(), "ov"); err != nil {
			t.Fatal(err)
		}
		eventually(t, time.Minute, "a off its channels", func() bool { return len(a.p.Joined("ov")) == 0 })
		eventually(t, time.Minute, "a gone from b's tm_demo", func() bool { return !slices.Contains(bb.p.TopicPeers("ov", "tm_demo"), aPeer) })
		eventually(t, time.Minute, "a's beat gone from b's table", func() bool { return !inTable() })

		if err := a.h.StartInstance(context.Background(), "ov"); err != nil {
			t.Fatal(err)
		}
		eventually(t, time.Minute, "a back on its channels", func() bool {
			j := a.p.Joined("ov")
			return slices.Contains(j, "tm_demo") && slices.Contains(j, "tm_demo-live") && slices.Contains(j, "tm_chain_demo") && slices.Contains(j, "ls_demo-live")
		})
		eventually(t, time.Minute, "a back in b's tm_demo", func() bool { return slices.Contains(bb.p.TopicPeers("ov", "tm_demo"), aPeer) })
		eventually(t, time.Minute, "a's beat back at b", inTable)
	})
}
