//go:build step5

// Not built: step 5 (design-agreed-2026-12-05): this app is not ported to the host's chain service yet (apptest.NotPorted).
// These tests drove the app over the chain node, which is gone (plan-chain-slice-go.md G5); they come
// back, ported or removed, with the app.

package slice

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// over: method path (with X-Topics topics when given) through client, a libp2phttp client to another
// node's front; the answer, or the error.
func over(client *http.Client, method, path, topics string, body []byte) (reply, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, path, bytes.NewReader(body))
	if err != nil {
		return reply{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	if topics != "" {
		req.Header.Set("X-Topics", topics)
	}
	resp, err := client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return reply{status: resp.StatusCode, typ: resp.Header.Get("Content-Type"), body: b}, err
}

// H3: two hosts on loopback; host b's product code sends ordinary HTTP requests to host a's node
// over libp2phttp: a read is answered as a's own listener answers it, a submit is taken by a's
// instance (BRC-22 STEAK, its verdict at a), a handle a's node does not carry is 404, and once host
// a is stopped a request fails at once.
func TestFrontOverLibp2p(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		hs := network(t, b, 2)
		a, bb := hs[0], hs[1]
		ai, ok := a.p.AddrInfo("ov")
		if !ok {
			t.Fatal("no node at a")
		}
		client, err := bb.p.Client("ov", ai)
		if err != nil {
			t.Fatal(err)
		}

		// A read, answered as over a's own listener.
		const read = "/@ov/overlay/listTopicManagers"
		r, err := over(client, http.MethodGet, read, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if own := a.get(read); r.status != 200 || own.status != 200 || !bytes.Equal(r.body, own.body) {
			t.Fatalf("over libp2p %s, at a's listener %s", r, own)
		}

		// A request: a submit taken by a's instance.
		f := fundAll(t, hs, 2)
		tx := a.token(f, 0)
		r, err = over(client, http.MethodPost, "/@ov/overlay/submit", "tm_demo", a.beef(tx))
		if err != nil {
			t.Fatal(err)
		}
		if r.status != 200 || !strings.Contains(string(r.body), "tm_demo") {
			t.Fatalf("submit over libp2p: %s", r)
		}
		if v, _ := a.verdict("ov", tx); v != "admitted" {
			t.Fatalf("a's verdict: %q", v)
		}

		// A handle a's node does not carry; a path that names none.
		for _, p := range []string{"/@nobody/overlay/listTopicManagers", "/overlay/listTopicManagers"} {
			r, err := over(client, http.MethodGet, p, "", nil)
			if err != nil || r.status != http.StatusNotFound || !strings.Contains(string(r.body), `"code":"ERR_NO_INSTANCE"`) {
				t.Fatalf("%s: %s %v", p, r, err)
			}
		}
		// A stopped instance there: the front's own 404.
		if err := a.h.StopInstance(context.Background(), "ov"); err != nil {
			t.Fatal(err)
		}
		if r, err := over(client, http.MethodGet, read, "", nil); err != nil || r.status != http.StatusNotFound {
			t.Fatalf("a stopped instance over libp2p: %s %v", r, err)
		}
		if err := a.h.StartInstance(context.Background(), "ov"); err != nil {
			t.Fatal(err)
		}

		// Host a stopped: a request fails at once.
		a.p.Close()
		a.stop()
		t0 := time.Now()
		if r, err := over(client, http.MethodGet, read, "", nil); err == nil {
			t.Fatalf("host a stopped, answered: %s", r)
		}
		if d := time.Since(t0); d > 5*time.Second {
			t.Fatalf("host a stopped: the errors took %s", d)
		}
	})
}

// H6: on a shared-key host the ONE node carries every running instance of the host — not the chain
// node, not a stopped one — from the start and as instances are made, stopped and started: an instance
// that serves no topic is answered over libp2p and Client works from it. With a key per instance
// nothing changes: an instance that serves nothing has no node.
func TestFrontOverLibp2pSharedKey(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		ctx := context.Background()
		host := func(shared bool) *netHost {
			e := prepare(t, b, opts{})
			if shared {
				e.cfg.KeyFile, _ = sharedKey(t)
			}
			p := e.peers()
			e.start()
			e.startPeers(p)
			return &netHost{e, p}
		}
		a, bb := host(true), host(true)
		// Instances serving nothing, made after the start: x at b (the client's), pl at a.
		if _, err := bb.h.Maker().Create(ctx, "x", bb.ovImage); err != nil {
			t.Fatal(err)
		}
		if _, err := a.h.Maker().Create(ctx, "pl", a.ovImage); err != nil {
			t.Fatal(err)
		}
		if j := a.p.Joined("pl"); len(j) != 0 {
			t.Fatalf("pl serves nothing and is on %v", j)
		}
		ai, ok := a.p.AddrInfo("pl")
		if !ok {
			t.Fatal("pl: no node at a")
		}
		client, err := bb.p.Client("x", ai)
		if err != nil {
			t.Fatal(err)
		}
		const read = "/@pl/overlay/listTopicManagers"
		answered := func(c *http.Client) {
			t.Helper()
			r, err := over(c, http.MethodGet, read, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if own := a.get(read); r.status != 200 || own.status != 200 || !bytes.Equal(r.body, own.body) {
				t.Fatalf("over libp2p %s, at a's listener %s", r, own)
			}
		}
		notCarried := func(c *http.Client, path string) {
			t.Helper()
			r, err := over(c, http.MethodGet, path, "", nil)
			if err != nil || r.status != http.StatusNotFound || !strings.Contains(string(r.body), `"code":"ERR_NO_INSTANCE"`) {
				t.Fatalf("%s: %s %v", path, r, err)
			}
		}
		answered(client)
		// The chain node is not carried.
		notCarried(client, "/@"+node+"/chain/tip")

		// Stopped: not carried (404), no Client from it; started again: answered.
		if err := a.h.StopInstance(ctx, "pl"); err != nil {
			t.Fatal(err)
		}
		notCarried(client, read)
		if _, err := a.p.Client("pl", peer.AddrInfo{ID: ai.ID}); err == nil {
			t.Fatal("a Client from a stopped instance")
		}
		if err := a.h.StartInstance(ctx, "pl"); err != nil {
			t.Fatal(err)
		}
		answered(client)

		// From the start: host a restarted, its one node carries pl at once.
		a.p.Close()
		a.stop()
		a.p = a.peers()
		a.start()
		a.startPeers(a.p)
		ai2, ok := a.p.AddrInfo("pl")
		if !ok || ai2.ID != ai.ID {
			t.Fatalf("after the restart: %v %v (the one node's ID %s)", ai2, ok, ai.ID)
		}
		client2, err := bb.p.Client("x", ai2)
		if err != nil {
			t.Fatal(err)
		}
		answered(client2)

		// A key per instance: an instance serving nothing has no node.
		c := host(false)
		if _, err := c.h.Maker().Create(ctx, "pl", c.ovImage); err != nil {
			t.Fatal(err)
		}
		if _, ok := c.p.AddrInfo("pl"); ok {
			t.Fatal("per-instance keys: pl, serving nothing, has a node")
		}
		if _, err := c.p.Client("pl", ai); err == nil {
			t.Fatal("per-instance keys: a Client from pl, serving nothing")
		}
	})
}
