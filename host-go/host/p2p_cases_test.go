package host

// GHW's case `p2p` (fixtures/manager-cases.ts case 7): the Node router ran with its P2PHost and OverlaySync replaced
// by stand-ins recording every call with its bytes; here Options.P2P and Options.Sync are the same stand-ins. Per
// step the calls are compared per (call, handle) in order: what the Node router does on one thread the Go host
// does on several goroutines (the load's known peers beside its catch-up; the announcement chain beside the
// membership events), so only the order of one kind of call to one instance is the router's to keep — and the
// known peers' dials (askKnownPeers, four at a time) and the reconciles after them are compared as sets: they
// run at once on both hosts, their order a scheduler's.

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"

	"github.com/libp2p/go-libp2p/core/peer"

	"github.com/shruggr/skein/host-go/membership"
)

type recorder struct {
	mu    sync.Mutex
	calls []map[string]any
	fail  map[string]bool
}

func (r *recorder) add(c map[string]any) {
	r.mu.Lock()
	r.calls = append(r.calls, c)
	r.mu.Unlock()
}

func (r *recorder) take() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.calls
	r.calls = nil
	return out
}

// p2p: a new stand-in P2PHost (no node yet) recording into r.
func (r *recorder) p2p() *standIn { return &standIn{r: r, nodes: map[string]bool{}} }

// The Sync stand-in.
func (r *recorder) Admit(handle, app, topic, txid, from string) {
	r.add(map[string]any{"call": "admit", "handle": handle, "app": app, "topic": topic, "txid": txid, "from": from})
}
func (r *recorder) Beat(handle, liveTopic string, b membership.Beat) {
	r.add(map[string]any{"call": "beat", "handle": handle, "topic": liveTopic, "sender": hex.EncodeToString(b.Sender), "at": b.At, "body": hex.EncodeToString(b.Body), "from": b.From})
}
func (r *recorder) Reconnect(handle, app, topic, p string) {
	r.add(map[string]any{"call": "reconnect", "handle": handle, "app": app, "topic": topic, "peer": p})
}

type standIn struct {
	r     *recorder
	mu    sync.Mutex
	nodes map[string]bool
}

func (s *standIn) Declare(handle string, c *NodeConfig) error {
	var cfg any
	s.mu.Lock()
	if c != nil {
		cfg = map[string]any{"topics": append([]string{}, c.Topics...)}
		s.nodes[handle] = true
	} else {
		delete(s.nodes, handle)
	}
	s.mu.Unlock()
	s.r.add(map[string]any{"call": "declare", "handle": handle, "config": cfg})
	return nil
}
func (s *standIn) Beacons(handle string, bs []membership.Beacon) {
	l := []any{}
	for _, b := range bs {
		l = append(l, map[string]any{"app": b.App, "topic": b.Topic, "every": b.Every, "body": hex.EncodeToString(b.Body)})
	}
	s.r.add(map[string]any{"call": "beacons", "handle": handle, "beacons": l})
}
func (s *standIn) Liveness(handle string, ls []membership.Live) {
	l := []any{}
	for _, x := range ls {
		l = append(l, map[string]any{"app": x.App, "topic": x.Topic, "window": x.Window})
	}
	s.r.add(map[string]any{"call": "liveness", "handle": handle, "live": l})
}
func (s *standIn) Publish(handle, topic string, body []byte) (int, error) {
	s.r.add(map[string]any{"call": "publish", "handle": handle, "topic": topic, "body": hex.EncodeToString(body)})
	s.r.mu.Lock()
	failed := s.r.fail[topic]
	delete(s.r.fail, topic)
	s.r.mu.Unlock()
	if failed {
		return 0, fmt.Errorf("the stand-in refuses this publish")
	}
	return 2, nil
}
func (s *standIn) PeerID(handle string) string { return "self-" + handle }
func (s *standIn) Connect(_ context.Context, handle, p string, addrs []string) error {
	s.r.add(map[string]any{"call": "connect", "handle": handle, "peer": p, "addrs": append([]string{}, addrs...)})
	if strings.HasPrefix(p, "gone") {
		return fmt.Errorf("the stand-in cannot reach it")
	}
	return nil
}
func (s *standIn) HasNode(handle string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodes[handle]
}
func (s *standIn) PeerAddrs(_, p string) []string { return []string{"/ip4/127.0.0.1/tcp/4001/p2p/" + p} }

// sameCalls: per (call, handle), the same calls in the same order.
func (r *run) sameCalls(where string, got []map[string]any, want json.RawMessage) {
	r.t.Helper()
	var w []map[string]any
	if len(want) > 0 {
		if err := json.Unmarshal(want, &w); err != nil {
			r.t.Fatalf("%s: %v", where, err)
		}
	}
	gb, _ := json.Marshal(r.norm(got))
	var g []map[string]any
	_ = json.Unmarshal(gb, &g)
	group := func(l []map[string]any) map[string][]any {
		out := map[string][]any{}
		for _, c := range l {
			k := fmt.Sprint(c["call"], " ", c["handle"])
			out[k] = append(out[k], c)
		}
		return out
	}
	gg, ww := group(g), group(w)
	for _, m := range []map[string][]any{gg, ww} {
		for k, l := range m {
			if strings.HasPrefix(k, "connect ") || strings.HasPrefix(k, "reconnect ") {
				sort.Slice(l, func(i, j int) bool { a, _ := json.Marshal(l[i]); b, _ := json.Marshal(l[j]); return string(a) < string(b) })
			}
		}
	}
	if !reflect.DeepEqual(gg, ww) {
		for k := range ww {
			if !reflect.DeepEqual(gg[k], ww[k]) {
				a, _ := json.Marshal(gg[k])
				b, _ := json.Marshal(ww[k])
				r.t.Errorf("%s: %s\n  go:   %s\n  node: %s", where, k, cut(string(a)), cut(string(b)))
			}
		}
		for k := range gg {
			if _, ok := ww[k]; !ok {
				a, _ := json.Marshal(gg[k])
				r.t.Errorf("%s: %s only on Go: %s", where, k, cut(string(a)))
			}
		}
	}
}

// doP2P: case p2p's own ops (manager-cases.ts "GHW").
func (r *run) doP2P(op string, a map[string]any) (any, bool) {
	t, h := r.t, r.h
	switch op {
	case "failPublish":
		r.rec.mu.Lock()
		r.rec.fail[str(a, "topic")] = true
		r.rec.mu.Unlock()
		return nil, true
	case "inbound":
		id, err := peer.Decode(str(a, "from"))
		if err != nil {
			t.Fatal(err)
		}
		v := h.Inbound(str(a, "handle"), str(a, "topic"), []byte(id), unhex(t, str(a, "body")))
		return map[string]any{"verdict": []string{"accept", "reject", "ignore"}[v]}, true
	case "beat":
		sender := unhex(t, str(a, "sender"))
		h.OnBeat(str(a, "handle"), str(a, "topic"), membership.Beat{Sender: sender, At: int64(a["at"].(float64)), Body: unhex(t, str(a, "body")), From: str(a, "from")})
		return nil, true
	case "signBeat":
		sig, err := h.SignBeat(str(a, "handle"), unhex(t, str(a, "data")))
		if err != nil {
			return errorOf(err), true
		}
		return hex.EncodeToString(sig), true
	case "overlayRead":
		q := url.Values{}
		for k, v := range a["query"].(map[string]any) {
			q.Set(k, v.(string))
		}
		b, err := h.OverlayRead(context.Background(), str(a, "handle"), str(a, "app"), str(a, "fn"), q)
		if err != nil {
			return errorOf(err), true
		}
		return json.RawMessage(b), true
	case "topicPeers":
		ps, err := r.db.TopicPeers(str(a, "handle"), str(a, "topic"))
		if err != nil {
			t.Fatal(err)
		}
		out := []any{}
		for _, p := range ps {
			out = append(out, map[string]any{"peer": p.Peer, "addrs": p.Addrs, "lastSeen": p.LastSeen})
		}
		return out, true
	case "seenPeer":
		var addrs []string
		for _, x := range a["addrs"].([]any) {
			addrs = append(addrs, x.(string))
		}
		if err := r.db.SeenPeer(str(a, "handle"), str(a, "topic"), str(a, "peer"), addrs, r.ms); err != nil {
			t.Fatal(err)
		}
		return nil, true
	case "announcedNull":
		db, err := sql.Open("sqlite3", "file:"+filepath.Join(r.home, "host.db")+"?_busy_timeout=5000")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec("UPDATE instances SET announced = NULL WHERE handle = ?", str(a, "handle")); err != nil {
			t.Fatal(err)
		}
		return nil, true
	}
	return nil, false
}
