package compose

// The test ops that wait on the libp2p and sync wiring (I.19; build-GH10 item 1), to GH11's shapes (itest/i19.ts):
//
//	catchup          {handle}                                   → {published: [{topic, body}]}   host.CatchUp through a recording P2P
//	p2p              {handle}                                   → {peerId, addrs, handlesOn}     p2p PeerID / Addrs / HandlesOn
//	p2p-declare      {handle, topics}                           → {}                             p2p Declare
//	p2p-connect      {handle, peer, addrs}                      → {}                             p2p Connect
//	p2p-subscribers  {handle, topic}                            → result: [peer]                 p2p Subscribers
//	p2p-fetch        {handle, peer, method, url, headers, body, stream?} → {status, headers, body} p2p Fetch (the Go node as the client)
//	                 with stream: true                          → {status, headers, id}          at the answer's head; its body read on
//	p2p-fetch-body   {id}                                       → {body} | the body's error      the rest of that body, when it ends
//	sync-reconnect   {handle, app, topic, peer}                 → {}                             Sync.Reconnect (it runs on; `settled` waits)
//	frames           {clear?}                                   → result: [frame]                the recording transport (testtap.go)
//	fault            {match, when: before|after, once}          → {}                             the recording transport drops one
//
// Off unless SKEIN_TEST_CONTROL=on, as every test op (testops.go). With no libp2p (SKEIN_LIBP2P=off) every one but
// `catchup` answers the error errNoLibp2p.

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/host"
	"github.com/shruggr/skein/host-go/membership"
	"github.com/shruggr/skein/host-go/p2p"
)

func init() {
	TestOps = append(TestOps, "catchup", "p2p", "p2p-declare", "p2p-connect", "p2p-subscribers", "p2p-fetch", "p2p-fetch-body", "sync-reconnect", "frames", "fault")
	for k, v := range p2pOps {
		testOps[k] = v
	}
}

// needP2P: the op's run, refused on a host with no libp2p.
func needP2P(f func(h *Host, a args) (any, error)) func(h *Host, a args) (any, error) {
	return func(h *Host, a args) (any, error) {
		if h.P2P == nil {
			return nil, errNoLibp2p
		}
		return f(h, a)
	}
}

var p2pOps = map[string]testOp{
	// first-cut:177-183: the catch-up over a stand-in `router.p2p` (a node for every handle; each publish kept).
	"catchup": {map[string]string{"handle": "string"}, func(h *Host, a args) (any, error) {
		rec := &catchupP2P{}
		if err := h.Host.CatchUp(a.str("handle"), rec); err != nil {
			return nil, err
		}
		out := []any{}
		for _, p := range rec.published {
			out = append(out, door.Obj{{K: "topic", V: p.topic}, {K: "body", V: base64.StdEncoding.EncodeToString(p.body)}})
		}
		return door.Obj{{K: "published", V: out}}, nil
	}},
	"p2p": {map[string]string{"handle": "string"}, needP2P(func(h *Host, a args) (any, error) {
		handle := a.str("handle")
		return door.Obj{{K: "peerId", V: h.P2P.PeerID(handle)}, {K: "addrs", V: h.P2P.Addrs(handle)}, {K: "handlesOn", V: h.P2P.HandlesOn(handle)}}, nil
	})},
	"p2p-declare": {map[string]string{"handle": "string", "topics": "strings"}, needP2P(func(h *Host, a args) (any, error) {
		topics, _ := a.strs("topics")
		return nil, h.P2P.Declare(a.str("handle"), &p2p.InstanceConfig{Topics: topics})
	})},
	"p2p-connect": {map[string]string{"handle": "string", "peer": "string", "addrs": "strings"}, needP2P(func(h *Host, a args) (any, error) {
		addrs, _ := a.strs("addrs")
		return nil, h.P2P.Connect(context.Background(), a.str("handle"), a.str("peer"), addrs)
	})},
	"p2p-subscribers": {map[string]string{"handle": "string", "topic": "string"}, needP2P(func(h *Host, a args) (any, error) {
		return h.P2P.Subscribers(a.str("handle"), a.str("topic")), nil
	})},
	"p2p-fetch": {map[string]string{"handle": "string", "peer": "string", "method": "string", "url": "string", "headers": "object", "body": "string", "stream": "boolean?"}, needP2P(func(h *Host, a args) (any, error) {
		body, err := a.bytes("body")
		if err != nil {
			return nil, err
		}
		var rd io.Reader
		if len(body) > 0 {
			rd = bytes.NewReader(body)
		}
		req, err := http.NewRequest(a.str("method"), a.str("url"), rd)
		if err != nil {
			return nil, err
		}
		hs, _ := a.line["headers"].(map[string]any)
		for k, v := range hs {
			s, _ := v.(string)
			req.Header.Set(k, s)
		}
		res, err := h.Fetch(context.Background(), a.str("handle"), a.str("peer"), req)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(res.Header))
		for k := range res.Header {
			names = append(names, k)
		}
		sort.Strings(names)
		ho := door.Obj{}
		for _, k := range names {
			ho = append(ho, door.KV{K: strings.ToLower(k), V: strings.Join(res.Header.Values(k), ", ")})
		}
		// stream: the answer at its head (as a fetch resolves: Node's undici fetch, the adapter's Response), the body
		// read on and handed over by op p2p-fetch-body — an event stream held open by the peer is answered at all.
		if stream, _ := a.line["stream"].(bool); stream {
			id := h.bodies.read(res.Body)
			return door.Obj{{K: "status", V: res.StatusCode}, {K: "headers", V: ho}, {K: "id", V: id}}, nil
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			return nil, err
		}
		return door.Obj{{K: "status", V: res.StatusCode}, {K: "headers", V: ho}, {K: "body", V: base64.StdEncoding.EncodeToString(b)}}, nil
	})},
	"p2p-fetch-body": {map[string]string{"id": "string"}, needP2P(func(h *Host, a args) (any, error) {
		b, err := h.bodies.take(a.str("id"))
		if err != nil {
			return nil, err
		}
		return door.Obj{{K: "body", V: base64.StdEncoding.EncodeToString(b)}}, nil
	})},
	"sync-reconnect": {map[string]string{"handle": "string", "app": "string", "topic": "string", "peer": "string"}, needP2P(func(h *Host, a args) (any, error) {
		h.Sync.Reconnect(a.str("handle"), a.str("app"), a.str("topic"), a.str("peer"))
		return nil, nil
	})},
	"frames": {map[string]string{"clear": "boolean?"}, needP2P(func(h *Host, a args) (any, error) {
		clear, _ := a.line["clear"].(bool)
		return h.tap.take(clear), nil
	})},
	"fault": {map[string]string{"match": "string", "when": "before|after", "once": "boolean"}, needP2P(func(h *Host, a args) (any, error) {
		once, _ := a.line["once"].(bool)
		h.tap.setFault(fault{match: a.str("match"), when: a.str("when"), once: once})
		return nil, nil
	})},
}

// catchupP2P is the stand-in of first-cut:179: every handle has a node; each publish kept (0 recipients).
type catchupP2P struct {
	published []struct {
		topic string
		body  []byte
	}
}

var _ host.P2P = (*catchupP2P)(nil)

func (c *catchupP2P) Declare(string, *host.NodeConfig) error  { return nil }
func (c *catchupP2P) Beacons(string, []membership.Beacon)      {}
func (c *catchupP2P) Liveness(string, []membership.Live)       {}
func (c *catchupP2P) PeerID(string) string                     { return "" }
func (c *catchupP2P) HasNode(string) bool                      { return true }
func (c *catchupP2P) PeerAddrs(string, string) []string        { return []string{} }
func (c *catchupP2P) Connect(context.Context, string, string, []string) error { return errNoLibp2p }
func (c *catchupP2P) Publish(_ string, topic string, body []byte) (int, error) {
	c.published = append(c.published, struct {
		topic string
		body  []byte
	}{topic, append([]byte(nil), body...)})
	return 0, nil
}

// bodyTable: the bodies op p2p-fetch (stream) left being read, each until it ends; op p2p-fetch-body takes one.
type bodyTable struct {
	mu sync.Mutex
	n  int
	m  map[string]chan bodyResult
}

type bodyResult struct {
	b   []byte
	err error
}

// read starts reading body to its end (closing it); its id.
func (t *bodyTable) read(body io.ReadCloser) string {
	t.mu.Lock()
	t.n++
	id := strconv.Itoa(t.n)
	if t.m == nil {
		t.m = map[string]chan bodyResult{}
	}
	ch := make(chan bodyResult, 1)
	t.m[id] = ch
	t.mu.Unlock()
	go func() {
		defer body.Close()
		b, err := io.ReadAll(body)
		ch <- bodyResult{b, err}
	}()
	return id
}

// take waits for body id to end: what it read, or its error. Once.
func (t *bodyTable) take(id string) ([]byte, error) {
	t.mu.Lock()
	ch, ok := t.m[id]
	delete(t.m, id)
	t.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("p2p-fetch-body: no body %s (p2p-fetch with stream: true answers its id; each is taken once)", id)
	}
	r := <-ch
	return r.b, r.err
}
