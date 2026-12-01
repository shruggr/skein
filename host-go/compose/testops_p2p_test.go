package compose

import (
	"encoding/base64"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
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
