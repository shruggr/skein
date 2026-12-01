package p2p

// GH8's tests of the p2p Host (plan-go-host-g3-g5.md D "GH8"): Declare per key mode (master: a node per instance
// + the host node; one-key: one node, handles joining and leaving), the node's HTTP for the handles it carries,
// gossip into Inbound both ways, beats observed both ways into each side's liveness set and its stored beats (a bad
// signature rejected, a stale beat ignored), and discovery through the skein DHT between a Go and a Node node.
// Loopback only.

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ipfs/go-cid"
	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/membership"
	"github.com/shruggr/skein/host-go/wallet"
)

// memBeats is host.db live_beats in memory.
type memBeats struct {
	mu   sync.Mutex
	rows map[string]hostdb.Beat // "<handle> <topic> <sender>"
}

func (m *memBeats) PutBeat(handle, topic string, b hostdb.Beat) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b.Topic = topic
	m.rows[handle+" "+topic+" "+b.Sender] = b
	return nil
}

func (m *memBeats) BeatsOf(handle string, topic *string) ([]hostdb.Beat, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []hostdb.Beat
	for k, b := range m.rows {
		if strings.HasPrefix(k, handle+" ") && (topic == nil || b.Topic == *topic) {
			out = append(out, b)
		}
	}
	return out, nil
}

func (m *memBeats) DropBeats(handle string, topic, sender *string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, b := range m.rows {
		if strings.HasPrefix(k, handle+" ") && (topic == nil || b.Topic == *topic) && (sender == nil || b.Sender == *sender) {
			delete(m.rows, k)
		}
	}
	return nil
}

// testHost is a Go p2p Host on loopback with everything recorded.
type testHost struct {
	*Host
	signer  *keys.Signer
	beats   *memBeats
	mu      sync.Mutex
	lines   []string
	inbound []string
	told    []string
	verdict Verdict
}

func newTestHost(t *testing.T, s *keys.Signer, cfg Config) *testHost {
	th := &testHost{signer: s, beats: &memBeats{rows: map[string]hostdb.Beat{}}}
	proto := wallet.Protocol{Level: 2, Name: "metanet handles envelope"}
	h, err := New(Options{
		Config:  cfg,
		KeyOf:   s.PeerKey,
		HostKey: s.HostPeerKey(),
		Serve: func(handles func() []string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				_ = json.NewEncoder(w).Encode(map[string]any{"handles": handles(), "url": r.RequestURI, "host": r.Host, "len": len(b)})
			})
		},
		Inbound: func(handle string, c Inbound) Verdict {
			id, _ := peer.IDFromBytes(c.From)
			th.mu.Lock()
			defer th.mu.Unlock()
			th.inbound = append(th.inbound, fmt.Sprintf("%s %s %s %s %s", handle, c.Topic, id, hex.EncodeToString(c.SeqnoBytes()), c.Body))
			return th.verdict
		},
		Sign: func(handle string, data []byte) ([]byte, error) {
			return s.Wallet(handle, nil).CreateSignature(proto, "send", "anyone", data)
		},
		Identity: func(handle string) ([]byte, bool) { return s.InstanceKey(handle).PubKey().Compressed(), true },
		Beat: func(handle, topic string, b membership.Beat) {
			th.mu.Lock()
			defer th.mu.Unlock()
			th.told = append(th.told, fmt.Sprintf("%s %s %s %s", handle, topic, b.SenderHex(), b.Body))
		},
		Beats: th.beats,
		Log: func(source, line string) {
			th.mu.Lock()
			defer th.mu.Unlock()
			th.lines = append(th.lines, source+": "+line)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	th.Host = h
	t.Cleanup(func() { _ = h.Stop() })
	return th
}

func (th *testHost) said(prefix string) []string {
	th.mu.Lock()
	defer th.mu.Unlock()
	var out []string
	for _, l := range th.lines {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func loopback() Config {
	c := Loopback("regtest")
	c.Listen = []string{"/ip4/127.0.0.1/tcp/0"}
	c.DiscoveryMs = 3_600_000
	return c
}

func until(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestDeclareMasterKey: a node per instance; the host node beside them; a handle declared nil leaves (its node
// stops); declared again, topics follow with Node's lines; no node: Node's error.
func TestDeclareMasterKey(t *testing.T) {
	s := keys.Master(keyOf(t, jsKeyHex))
	th := newTestHost(t, s, loopback())
	if err := th.Declare("a", &InstanceConfig{Topics: []string{"t1"}}); err != nil {
		t.Fatal(err)
	}
	if err := th.Declare("b", &InstanceConfig{}); err != nil {
		t.Fatal(err)
	}
	if th.NodeCount() != 2 || th.PeerID("a") == th.PeerID("b") || th.Libp2p("a").ID().String() != th.PeerID("a") {
		t.Fatalf("nodes %d, a %s, b %s", th.NodeCount(), th.PeerID("a"), th.PeerID("b"))
	}
	if got := th.HandlesOn("a"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("handles on a: %v", got)
	}
	if err := th.HostNode(); err != nil || th.NodeCount() != 3 {
		t.Fatalf("host node: %v, %d nodes", err, th.NodeCount())
	}
	if err := th.Declare("a", &InstanceConfig{Topics: []string{"t2"}}); err != nil {
		t.Fatal(err)
	}
	if got := th.said("a: libp2p: topics"); len(got) != 1 || got[0] != "a: libp2p: topics t2 (+t2 −t1)" {
		t.Errorf("lines: %v", got)
	}
	if err := th.Declare("b", nil); err != nil || th.NodeCount() != 2 || th.Libp2p("b") != nil {
		t.Fatalf("b left: %v, %d nodes", err, th.NodeCount())
	}
	if _, err := th.Publish("b", "t", []byte("x")); err == nil || err.Error() != "this instance has no libp2p node (its config names no libp2p)" {
		t.Errorf("publish with no node: %v", err)
	}
	if _, err := th.Fetch(context.Background(), "b", th.PeerID("a"), &http.Request{}); err == nil {
		t.Error("fetch with no node")
	}
	start := th.said("a: libp2p: peer ")
	if len(start) != 1 || !strings.HasSuffix(start[0], "; topics t1; HTTP on /http/1.1; DHT off; UPnP off; bootstrap none") {
		t.Errorf("start line: %v", start)
	}
	if got := th.said("router: libp2p: the host node, peer " + th.hostID); len(got) != 1 {
		t.Errorf("host node line: %v", th.said("router"))
	}
}

// TestDeclareOneKey: one node carries every handle (the host node too); handles join and leave with Node's lines.
func TestDeclareOneKey(t *testing.T) {
	s := keys.OneKey(keyOf(t, jsKeyHex))
	th := newTestHost(t, s, loopback())
	for _, h := range []string{"a", "b", "c"} {
		if err := th.Declare(h, &InstanceConfig{Topics: []string{"t-" + h}, Listen: []string{"/ip4/127.0.0.1/tcp/0"}}); err != nil {
			t.Fatal(err)
		}
	}
	if th.NodeCount() != 1 || !slices.Equal(th.HandlesOn("b"), []string{"a", "b", "c"}) || th.PeerID("a") != th.PeerID("c") {
		t.Fatalf("one node: %d, %v", th.NodeCount(), th.HandlesOn("b"))
	}
	id := th.PeerID("a")
	if got := th.said("b: libp2p: on the node of its key"); len(got) != 1 || got[0] != "b: libp2p: on the node of its key "+id+" (2 instances); topics t-b" {
		t.Errorf("join line: %v", got)
	}
	if got := th.said("c: libp2p: its listen /ip4/127.0.0.1/tcp/0 not honoured: its key's node (" + id + ") carries 3 instances"); len(got) != 1 {
		t.Errorf("listen line: %v", th.said("c:"))
	}
	if err := th.HostNode(); err != nil || th.NodeCount() != 1 {
		t.Fatalf("the host node is the same key's: %v %d", err, th.NodeCount())
	}
	if err := th.Declare("b", nil); err != nil {
		t.Fatal(err)
	}
	if got := th.said("b: libp2p: left the node of its key"); len(got) != 1 || got[0] != "b: libp2p: left the node of its key "+id+" (2 instances on it)" {
		t.Errorf("leave line: %v", got)
	}
	if !slices.Equal(th.HandlesOn("a"), []string{"a", "c"}) || th.Libp2p("b") != nil {
		t.Errorf("after b left: %v", th.HandlesOn("a"))
	}
	_ = th.Declare("a", nil)
	_ = th.Declare("c", nil)
	if th.NodeCount() != 1 {
		t.Errorf("the host node stays with no handle: %d", th.NodeCount())
	}
}

// TestNodeHTTPAndGossipWithNode: a one-key Go host carrying two handles, the Node fixture as the peer — the node's
// HTTP answers with the handles it carries (both ways of asking), and gossip reaches each side's front door with
// the publisher's peer ID and seqno.
func TestNodeHTTPAndGossipWithNode(t *testing.T) {
	js := startJS(t, "--key", jsKeyHex, "--mode", "master", "--handle", "peer", "--topics", "g1")
	th := newTestHost(t, keys.OneKey(keyOf(t, goKeyHex)), loopback())
	if err := th.Declare("a", &InstanceConfig{Topics: []string{"g1"}}); err != nil {
		t.Fatal(err)
	}
	if err := th.Declare("b", &InstanceConfig{Topics: []string{"g1"}}); err != nil {
		t.Fatal(err)
	}
	if err := th.Connect(context.Background(), "a", js.Hello.NodePeerID, []string{js.Addr()}); err != nil {
		t.Fatal(err)
	}
	// JS → Go: the node's HTTP, the handles it carries
	r := js.Do(t, "fetch", map[string]any{"peer": th.PeerID("a"), "url": "/x?y"})
	var got map[string]any
	_ = json.Unmarshal([]byte(fmt.Sprint(r["text"])), &got)
	if fmt.Sprint(got["handles"]) != "[a b]" || got["url"] != "/x?y" || got["host"] != PeerHost(th.PeerID("a")) {
		t.Errorf("JS → Go: %v", r)
	}
	// Go → JS through Host.Fetch
	req, _ := http.NewRequest("POST", "/echo", strings.NewReader("body"))
	res, err := th.Fetch(context.Background(), "b", js.Hello.NodePeerID, req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(b), `"len":4`) {
		t.Errorf("Go → JS: %s", b)
	}
	// gossip both ways
	until(t, "the topic's peers met", 15*time.Second, func() bool {
		return slices.Contains(th.Subscribers("a", "g1"), js.Hello.NodePeerID) &&
			strings.Contains(fmt.Sprint(js.Do(t, "subscribers", map[string]any{"topic": "g1"})["peers"]), th.PeerID("a"))
	})
	time.Sleep(1500 * time.Millisecond)
	n, err := th.Publish("a", "g1", []byte("from go"))
	if err != nil || n != 1 {
		t.Fatalf("publish: %d %v", n, err)
	}
	pub := js.Do(t, "publish", map[string]any{"topic": "g1", "data": base64.StdEncoding.EncodeToString([]byte("from js"))})
	until(t, "both front doors called", 10*time.Second, func() bool {
		th.mu.Lock()
		defer th.mu.Unlock()
		return len(th.inbound) == 2
	})
	th.mu.Lock()
	want := []string{"a g1 " + js.Hello.NodePeerID + " " + fmt.Sprint(pub["seqno"]) + " from js", "b g1 " + js.Hello.NodePeerID + " " + fmt.Sprint(pub["seqno"]) + " from js"}
	slices.Sort(th.inbound)
	if !slices.Equal(th.inbound, want) {
		t.Errorf("Go front door: %v, want %v", th.inbound, want)
	}
	th.mu.Unlock()
	var seen []any
	until(t, "the Node front door called", 10*time.Second, func() bool {
		seen = append(seen, js.Do(t, "inbound", nil)["seen"].([]any)...)
		return len(seen) >= 1
	})
	s := seen[0].(map[string]any)
	if s["from"] != th.PeerID("a") || s["body"] != base64.StdEncoding.EncodeToString([]byte("from go")) || len(fmt.Sprint(s["seqno"])) != 16 {
		t.Errorf("Node front door: %v", s)
	}
}

// TestLivenessWithNode: beats both ways (Go beacons, Node beacons) into each side's liveness set, the beat hook
// and the stored beats; a beat with a bad signature rejected, a stale one ignored, on both sides.
func TestLivenessWithNode(t *testing.T) {
	const topic = "x-live"
	js := startJS(t, "--key", jsKeyHex, "--mode", "master", "--handle", "peer")
	s := keys.Master(keyOf(t, goKeyHex))
	th := newTestHost(t, s, loopback())
	if err := th.Declare("a", &InstanceConfig{}); err != nil {
		t.Fatal(err)
	}
	lives := []membership.Live{{App: "app", Topic: topic, Window: 60_000}}
	th.Liveness("a", lives)
	js.Do(t, "liveness", map[string]any{"lives": []map[string]any{{"app": "app", "topic": topic, "window": 60_000}}})
	if got := th.said("a: libp2p: liveness"); len(got) != 1 || got[0] != "a: libp2p: liveness x-live (app app)" {
		t.Errorf("liveness line: %v", got)
	}
	if err := th.Connect(context.Background(), "a", js.Hello.NodePeerID, []string{js.Addr()}); err != nil {
		t.Fatal(err)
	}
	until(t, "the topic's peers met", 15*time.Second, func() bool {
		return slices.Contains(th.Subscribers("a", topic), js.Hello.NodePeerID) &&
			strings.Contains(fmt.Sprint(js.Do(t, "subscribers", map[string]any{"topic": topic})["peers"]), th.PeerID("a"))
	})
	time.Sleep(1500 * time.Millisecond)
	th.Beacons("a", []membership.Beacon{{App: "app", Topic: topic, Every: 1000, Body: []byte("go anchor")}})
	js.Do(t, "beacons", map[string]any{"beacons": []map[string]any{{"app": "app", "topic": topic, "every": 1000, "body": base64.StdEncoding.EncodeToString([]byte("js anchor"))}}})
	goSender := hex.EncodeToString(s.InstanceKey("a").PubKey().Compressed())
	var jsSender string
	until(t, "each side keeps the other's beat", 15*time.Second, func() bool {
		jsSender = ""
		for _, b := range th.Live("a", topic) {
			if b.From == js.Hello.NodePeerID {
				jsSender = b.SenderHex()
			}
		}
		jsSees := false
		for _, b := range js.Do(t, "live", map[string]any{"topic": topic})["beats"].([]any) {
			if b.(map[string]any)["sender"] == goSender {
				jsSees = true
			}
		}
		return jsSender != "" && jsSees
	})
	// the Go side: its own beat and Node's in the set; Node's in the store and told to the hook; its own not told
	live := th.Live("a", topic)
	if len(live) != 2 {
		t.Errorf("Go live set: %d beats", len(live))
	}
	if rows, _ := th.beats.BeatsOf("a", nil); len(rows) != 2 {
		t.Errorf("Go stored: %d rows", len(rows))
	}
	th.mu.Lock()
	toldJS := false
	for _, x := range th.told {
		if strings.Contains(x, jsSender) && strings.HasSuffix(x, " js anchor") {
			toldJS = true
		}
		if strings.Contains(x, goSender) {
			t.Errorf("the hook was told the node's own beat: %s", x)
		}
	}
	th.mu.Unlock()
	if !toldJS {
		t.Errorf("the hook was not told Node's beat")
	}
	if beats, ok := th.LiveRead("a", "app", topic); !ok || len(beats) != 2 || beats[0].At < beats[1].At {
		t.Errorf("LiveRead: %v %v", beats, ok)
	}
	if _, ok := th.LiveRead("a", "other", topic); ok {
		t.Error("LiveRead for an app keeping none")
	}
	// the Node side's store holds the Go beat
	rows := js.Do(t, "stored", nil)["rows"].([]any)
	stored := false
	for _, r := range rows {
		if r.(map[string]any)["sender"] == goSender {
			stored = true
		}
	}
	if !stored {
		t.Errorf("Node stored: %v", rows)
	}
	// a bad signature: Go publishes a frame whose signature is not its sender's → Node rejects, keeps nothing new
	other := keys.Master(keyOf(t, strings.Repeat("44", 32)))
	bad, _ := membership.BeaconFrame(topic, []byte("forged"), time.Now().UnixMilli(), s.InstanceKey("z").PubKey().Compressed(), func(d []byte) ([]byte, error) {
		return other.Wallet("z", nil).CreateSignature(wallet.Protocol{Level: 2, Name: "metanet handles envelope"}, "send", "anyone", d)
	})
	if _, err := th.Publish("a", topic, bad); err != nil {
		t.Fatal(err)
	}
	// a stale one, well signed (at = now - 2 windows) from Node → Go ignores it
	stale := js.Do(t, "frame", map[string]any{"topic": topic, "body": base64.StdEncoding.EncodeToString([]byte("stale")), "at": time.Now().UnixMilli() - 120_000})
	js.Do(t, "publish", map[string]any{"topic": topic, "data": base64.StdEncoding.EncodeToString(mustHex(t, fmt.Sprint(stale["frame"])))})
	// and Node publishes a forged one → Go rejects
	forged, _ := membership.BeaconFrame(topic, []byte("forged js"), time.Now().UnixMilli(), mustHex(t, jsSender), func(d []byte) ([]byte, error) {
		return other.Wallet("y", nil).CreateSignature(wallet.Protocol{Level: 2, Name: "metanet handles envelope"}, "send", "anyone", d)
	})
	js.Do(t, "publish", map[string]any{"topic": topic, "data": base64.StdEncoding.EncodeToString(forged)})
	time.Sleep(2 * time.Second)
	for _, b := range th.Live("a", topic) {
		if string(b.Body) == "stale" || string(b.Body) == "forged js" {
			t.Errorf("Go kept %q", b.Body)
		}
	}
	for _, b := range js.Do(t, "live", map[string]any{"topic": topic})["beats"].([]any) {
		if body, _ := base64.StdEncoding.DecodeString(fmt.Sprint(b.(map[string]any)["body"])); string(body) == "forged" {
			t.Errorf("Node kept the forged beat")
		}
	}
	// unliveness: the topic left with Node's line, the stored beats dropped
	th.Liveness("a", nil)
	if got := th.said("a: libp2p: x-live left"); len(got) != 1 {
		t.Errorf("left line: %v", th.said("a:"))
	}
	if rows, _ := th.beats.BeatsOf("a", nil); len(rows) != 0 {
		t.Errorf("stored after unliveness: %d", len(rows))
	}
	th.Beacons("a", nil)
	if got := th.said("a: libp2p: beacon x-live (app app)"); len(got) != 2 || got[0] != "a: libp2p: beacon x-live (app app) every 1000 ms, 9 bytes" || got[1] != "a: libp2p: beacon x-live (app app) stopped" {
		t.Errorf("beacon lines: %v", got)
	}
}

func cidOf(t *testing.T, topic string) cid.Cid {
	c, err := cid.Cast(membership.TopicCID(topic))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func mustHex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestDHTWithNode: a Go node and a Node node, each with the skein DHT (server, regtest) and the same topic: each
// finds the other as the topic CID's provider (provide / findProviders on /skein/kad/regtest/1.0.0).
func TestDHTWithNode(t *testing.T) {
	js := startJS(t, "--key", jsKeyHex, "--mode", "master", "--handle", "peer", "--topics", "dht-topic", "--dht", "server", "--network", "regtest", "--discovery", "1000")
	cfg := loopback()
	cfg.DHT = "server"
	cfg.Network = "regtest"
	cfg.DiscoveryMs = 1000
	cfg.Bootstrap = []string{js.Addr()}
	th := newTestHost(t, keys.Master(keyOf(t, goKeyHex)), cfg)
	if err := th.Declare("a", &InstanceConfig{Topics: []string{"dht-topic"}}); err != nil {
		t.Fatal(err)
	}
	n, _ := th.nodeOf("a")
	if got := n.h.Mux().Protocols(); !slices.Contains(got, "/skein/kad/regtest/1.0.0") {
		t.Fatalf("the Go node's protocols: %v", got)
	}
	until(t, "Node finds the Go node providing the topic", 30*time.Second, func() bool {
		return strings.Contains(fmt.Sprint(js.Do(t, "providers", map[string]any{"topic": "dht-topic", "ms": 3000})["peers"]), th.PeerID("a"))
	})
	c := cidOf(t, "dht-topic")
	until(t, "Go finds the Node node providing the topic", 30*time.Second, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		for p := range n.dht.FindProvidersAsync(ctx, c, 0) {
			if p.ID.String() == js.Hello.NodePeerID {
				return true
			}
		}
		return false
	})
	if got := th.said("a: libp2p: peer "); len(got) != 1 || !strings.Contains(got[0], "DHT server (/skein/kad/regtest/1.0.0); UPnP off; bootstrap "+js.Addr()) {
		t.Errorf("start line: %v", got)
	}
}
