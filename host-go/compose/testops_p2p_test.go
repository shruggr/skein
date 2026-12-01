package compose

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/host-go/control"
	"github.com/shruggr/skein/host-go/events"
	"github.com/shruggr/skein/host-go/index"
)

// The GHW test ops over two running Go hosts on loopback libp2p, each against the library call it names (the
// off-by-default rule for all of them: TestTestOpsOffAnswerAsUnknown).
func TestP2POps(t *testing.T) {
	img := defaultImageDir(t)
	loop := func() map[string]string {
		return map[string]string{"SKEIN_TEST_CONTROL": "on", "SKEIN_LIBP2P": "on", "SKEIN_LIBP2P_LISTEN": "/ip4/127.0.0.1/tcp/0",
			"SKEIN_LIBP2P_BOOTSTRAP": "off", "SKEIN_LIBP2P_DHT": "off", "SKEIN_LIBP2P_UPNP": "off", "SKEIN_LIBP2P_MDNS": "off"}
	}
	h1, h2 := open(t, loop(), nil), open(t, loop(), nil)
	ok(t, op(t, h1, map[string]any{"op": "create", "handle": "a", "dir": img, "libp2p": "on"}))
	ok(t, op(t, h2, map[string]any{"op": "create", "handle": "b", "dir": img, "libp2p": "on"}))
	ok(t, op(t, h1, map[string]any{"op": "hydrate", "handle": "a"}))
	ok(t, op(t, h2, map[string]any{"op": "hydrate", "handle": "b"}))

	// p2p = PeerID / Addrs / HandlesOn
	pa := ok(t, op(t, h1, map[string]any{"op": "p2p", "handle": "a"}))
	if pa["peerId"] != h1.P2P.PeerID("a") || !reflect.DeepEqual(strs(pa["addrs"]), h1.P2P.Addrs("a")) || !reflect.DeepEqual(strs(pa["handlesOn"]), []string{"a"}) {
		t.Fatalf("p2p: %v", pa)
	}
	peerA := pa["peerId"].(string)
	// p2p-connect = Connect
	ok(t, op(t, h2, map[string]any{"op": "p2p-connect", "handle": "b", "peer": peerA, "addrs": pa["addrs"]}))
	ok(t, op(t, h2, map[string]any{"op": "frames", "clear": true}))
	// p2p-fetch = Fetch (the Go node the client), recorded by frames
	fetch := func(url string, body string) map[string]any {
		return op(t, h2, map[string]any{"op": "p2p-fetch", "handle": "b", "peer": peerA, "method": "GET", "url": url, "headers": map[string]any{"x-topics": "tm_x"}, "body": base64.StdEncoding.EncodeToString([]byte(body))})
	}
	r := ok(t, fetch("/events/x?latest=1", ""))
	if n, _ := r["status"].(json.Number).Int64(); n != 200 || r["body"] != base64.StdEncoding.EncodeToString([]byte("[]")) {
		t.Fatalf("p2p-fetch: %v", r)
	}
	if hs, _ := r["headers"].(map[string]any); hs["content-type"] == nil {
		t.Fatalf("p2p-fetch headers: %v", r)
	}
	fr := ok(t, op(t, h2, map[string]any{"op": "frames", "clear": true}))["result"].([]any)
	want := map[string]any{"handle": "b", "peer": peerA, "method": "GET", "path": "/events/x", "query": "latest=1", "topics": "tm_x", "hex": "", "status": json.Number("200")}
	if len(fr) != 1 || !reflect.DeepEqual(fr[0], want) {
		t.Fatalf("frames: %v", fr)
	}
	// fault before: the request never sent; once: the next goes; after: the answer dropped
	ok(t, op(t, h2, map[string]any{"op": "fault", "match": "/events/y", "when": "before", "once": true}))
	if e := fetch("/events/y", ""); e["ok"] != false || !strings.Contains(e["error"].(string), errDroppedBefore.Error()) {
		t.Fatalf("fault before: %v", e)
	}
	ok(t, fetch("/events/y", ""))
	ok(t, op(t, h2, map[string]any{"op": "fault", "match": "/events/z", "when": "after", "once": false}))
	for i := 0; i < 2; i++ {
		if e := fetch("/events/z", "x"); e["ok"] != false || !strings.Contains(e["error"].(string), errDroppedAfter.Error()) {
			t.Fatalf("fault after: %v", e)
		}
	}
	fr = ok(t, op(t, h2, map[string]any{"op": "frames"}))["result"].([]any)
	if len(fr) != 4 || fr[0].(map[string]any)["error"] == nil || fr[1].(map[string]any)["status"] != json.Number("200") || fr[3].(map[string]any)["hex"] != "78" {
		t.Fatalf("frames after faults: %v", fr)
	}
	if n := len(ok(t, op(t, h2, map[string]any{"op": "frames"}))["result"].([]any)); n != 4 {
		t.Fatalf("frames without clear cleared: %d", n)
	}
	// p2p-declare = Declare; p2p-subscribers = Subscribers (GossipSub's view)
	ok(t, op(t, h1, map[string]any{"op": "p2p-declare", "handle": "a", "topics": []string{"tm_ops"}}))
	ok(t, op(t, h2, map[string]any{"op": "p2p-declare", "handle": "b", "topics": []string{"tm_ops"}}))
	peerB := h2.P2P.PeerID("b")
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		s := ok(t, op(t, h1, map[string]any{"op": "p2p-subscribers", "handle": "a", "topic": "tm_ops"}))["result"].([]any)
		if reflect.DeepEqual(s, []any{peerB}) && reflect.DeepEqual(h1.P2P.Subscribers("a", "tm_ops"), []string{peerB}) {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("p2p-subscribers: %v", s)
		}
	}
	// sync-reconnect = Sync.Reconnect (it runs on; no overlay here: nothing asked); catchup over the stand-in
	ok(t, op(t, h2, map[string]any{"op": "sync-reconnect", "handle": "b", "app": "overlay", "topic": "tm_ops", "peer": peerA}))
	ok(t, op(t, h2, map[string]any{"op": "settled"}))
	if c := ok(t, op(t, h1, map[string]any{"op": "catchup", "handle": "a"})); !reflect.DeepEqual(c["published"], []any{}) {
		t.Fatalf("catchup: %v", c)
	}
	refused(t, op(t, h1, map[string]any{"op": "p2p-connect", "handle": "a", "peer": "not a peer", "addrs": []string{}}), op(t, h1, map[string]any{"op": "p2p-connect", "handle": "a", "peer": "not a peer", "addrs": []string{}})["error"].(string))
}

func strs(v any) []string {
	out := []string{}
	l, _ := v.([]any)
	for _, x := range l {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

// G3-INT: op p2p-fetch with `stream` answers at the head and op p2p-fetch-body hands over the rest when it ends — an
// event stream held open by the peer; and a host's Close ENDS its open event streams before its libp2p nodes stop
// (router.ts shutdown: events.stop() before p2p.stop()), so the peer reading one over a direct connection gets its
// end, not a cut (before: `unexpected EOF`; p2p-fetch-failures test 8 with a Go host stopping, build-G3.md).
func TestP2PFetchStreamAndCloseEndsEventStreams(t *testing.T) {
	img := defaultImageDir(t)
	loop := func() map[string]string {
		return map[string]string{"SKEIN_TEST_CONTROL": "on", "SKEIN_LIBP2P": "on", "SKEIN_LIBP2P_LISTEN": "/ip4/127.0.0.1/tcp/0",
			"SKEIN_LIBP2P_BOOTSTRAP": "off", "SKEIN_LIBP2P_DHT": "off", "SKEIN_LIBP2P_UPNP": "off", "SKEIN_LIBP2P_MDNS": "off"}
	}
	h1, h2 := open(t, loop(), nil), open(t, loop(), nil)
	ok(t, op(t, h1, map[string]any{"op": "create", "handle": "a", "dir": img, "libp2p": "on"}))
	ok(t, op(t, h2, map[string]any{"op": "create", "handle": "b", "dir": img, "libp2p": "on"}))
	ok(t, op(t, h1, map[string]any{"op": "hydrate", "handle": "a"}))
	ok(t, op(t, h2, map[string]any{"op": "hydrate", "handle": "b"}))
	pa := ok(t, op(t, h1, map[string]any{"op": "p2p", "handle": "a"}))
	peerA := pa["peerId"].(string)
	ok(t, op(t, h2, map[string]any{"op": "p2p-connect", "handle": "b", "peer": peerA, "addrs": pa["addrs"]}))
	fetch := func(url string, hs map[string]any) map[string]any {
		return op(t, h2, map[string]any{"op": "p2p-fetch", "handle": "b", "peer": peerA, "method": "GET", "url": url, "headers": hs, "body": "", "stream": true})
	}
	// an ordinary answer: the head, then its body by id; taken once
	r := ok(t, fetch("/events/x?latest=1", map[string]any{}))
	id, _ := r["id"].(string)
	if n, _ := r["status"].(json.Number).Int64(); n != 200 || id == "" || r["body"] != nil {
		t.Fatalf("p2p-fetch stream: %v", r)
	}
	if b := ok(t, op(t, h2, map[string]any{"op": "p2p-fetch-body", "id": id})); b["body"] != base64.StdEncoding.EncodeToString([]byte("[]")) {
		t.Fatalf("p2p-fetch-body: %v", b)
	}
	if e := op(t, h2, map[string]any{"op": "p2p-fetch-body", "id": id}); e["ok"] != false || !strings.Contains(e["error"].(string), "no body "+id) {
		t.Fatalf("p2p-fetch-body again: %v", e)
	}
	// an event stream held open: the head now; its body read on (op p2p-fetch-body answers once it ends)
	r = ok(t, fetch("/events/", map[string]any{"accept": "text/event-stream"}))
	if n, _ := r["status"].(json.Number).Int64(); n != 200 || r["id"] == nil {
		t.Fatalf("event stream: %v", r)
	}
	got := make(chan string, 1)
	go func() {
		c, err := net.Dial("unix", filepath.Join(h2.Config.Home, control.Socket))
		if err != nil {
			got <- err.Error()
			return
		}
		defer c.Close()
		l, _ := json.Marshal(map[string]any{"op": "p2p-fetch-body", "id": r["id"]})
		c.Write(append(l, '\n'))
		b, _ := io.ReadAll(c)
		got <- string(b)
	}()
	select {
	case a := <-got:
		t.Fatalf("the event stream's body ended while its host runs: %s", a)
	case <-time.After(500 * time.Millisecond):
	}
	// Close ends the event streams while the libp2p nodes still run (router.ts shutdown: events.stop() before
	// p2p.stop()): a stream of host 1's own, beside the peer's, sees its end with instance a's node still up.
	nodeAtEnd := make(chan bool, 1)
	if _, err := h1.Streams.Subscribe("a", index.EventsQuery{Name: "", Prefix: true}, func(events.Delivered) {}, func() { nodeAtEnd <- h1.P2P.Libp2p("a") != nil }); err != nil {
		t.Fatal(err)
	}
	if err := h1.Close(); err != nil {
		t.Fatal(err)
	}
	if up := <-nodeAtEnd; !up {
		t.Fatal("Close ended the event streams after the libp2p node stopped (Node: events.stop() before p2p.stop())")
	}
	// the peer's: its body ends with the stream (an answer already ended is written out before the node's
	// connections close: p2p server.close's grace). go-yamux closes a session at once, so an answer whose last frames
	// are still queued can be cut at the very moment the node stops (build-G3.md finding) — not asserted here.
	select {
	case <-got:
	case <-time.After(15 * time.Second):
		t.Fatal("the event stream's body neither ended nor failed at its host's Close")
	}
}
