package p2p

// [P] /.well-known/libp2p/protocols: the same raw requests to the Node host's node (@libp2p/http's registrar
// answers it itself, on a stream's first request) and to a Go Host's node — status, the headers the registrar sets,
// and the body equal; a second request on the same stream reaches the node's handler on both.

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
)

// rawAnswer: the bytes a node sends back for one request on a fresh stream (read until it closes or 2 s).
func rawAnswer(t *testing.T, raw host.Host, addr, rq string) string {
	m, _ := ma.NewMultiaddr(addr)
	ai, _ := peer.AddrInfoFromP2pAddr(m)
	ctx, cancel := context.WithTimeout(context.Background(), bound)
	defer cancel()
	if err := raw.Connect(ctx, *ai); err != nil {
		t.Fatal(err)
	}
	s, err := raw.NewStream(ctx, ai.ID, HTTPProtocol)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	_, _ = s.Write([]byte(rq))
	_ = s.SetReadDeadline(time.Now().Add(2 * time.Second))
	b, _ := io.ReadAll(s)
	return string(b)
}

func TestWellKnownLikeNode(t *testing.T) {
	js := startJS(t, "--key", jsKeyHex, "--mode", "master", "--handle", "peer")
	gh := ffHost(t, "srv", scripted(nil))
	raw, _ := rawNode(t)
	ask := func(addr string, reqs ...string) []*http.Response {
		m, _ := ma.NewMultiaddr(addr)
		ai, _ := peer.AddrInfoFromP2pAddr(m)
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		if err := raw.Connect(ctx, *ai); err != nil {
			t.Fatal(err)
		}
		s, err := raw.NewStream(ctx, ai.ID, HTTPProtocol)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		_ = s.SetDeadline(time.Now().Add(5 * time.Second))
		br := bufio.NewReader(s)
		var out []*http.Response
		for _, rq := range reqs {
			if _, err := s.Write([]byte(rq)); err != nil {
				break
			}
			req, _ := http.ReadRequest(bufio.NewReader(strings.NewReader(rq)))
			res, err := http.ReadResponse(br, req)
			if err != nil {
				out = append(out, nil)
				break
			}
			b, _ := io.ReadAll(res.Body)
			res.Body = io.NopCloser(strings.NewReader(string(b)))
			out = append(out, res)
		}
		return out
	}
	headers := []string{"content-type", "content-length", "access-control-allow-origin", "access-control-allow-methods", "access-control-allow-headers", "vary", "allow"}
	cases := []string{
		"GET /.well-known/libp2p/protocols HTTP/1.1\r\nhost: x\r\n\r\n",
		"GET /.well-known/libp2p/protocols?q=1 HTTP/1.1\r\nhost: x\r\norigin: https://o.example\r\n\r\n",
		"OPTIONS /.well-known/libp2p/protocols HTTP/1.1\r\nhost: x\r\norigin: https://o.example\r\naccess-control-request-method: GET\r\naccess-control-request-headers: x-a\r\n\r\n",
		"POST /.well-known/libp2p/protocols HTTP/1.1\r\nhost: x\r\ncontent-length: 0\r\n\r\n",
	}
	for _, c := range cases {
		n := ask(js.Addr(), c)
		g := ask(tcpAddr(gh, "srv"), c)
		if len(n) != 1 || len(g) != 1 || n[0] == nil || g[0] == nil {
			t.Fatalf("%q: Node %v, Go %v", c, n, g)
		}
		nb, _ := io.ReadAll(n[0].Body)
		gb, _ := io.ReadAll(g[0].Body)
		if n[0].StatusCode != g[0].StatusCode || string(nb) != string(gb) {
			t.Errorf("%q: Node %d %q, Go %d %q", strings.SplitN(c, "\r\n", 2)[0], n[0].StatusCode, nb, g[0].StatusCode, gb)
		}
		for _, h := range headers {
			if n[0].Header.Get(h) != g[0].Header.Get(h) {
				t.Errorf("%q %s: Node %q, Go %q", strings.SplitN(c, "\r\n", 2)[0], h, n[0].Header.Get(h), g[0].Header.Get(h))
			}
		}
		t.Logf("%s → %d %q (both)", strings.SplitN(c, "\r\n", 2)[0], n[0].StatusCode, nb)
		nr, gr := rawAnswer(t, raw, js.Addr(), c), rawAnswer(t, raw, tcpAddr(gh, "srv"), c)
		if nr != gr {
			t.Errorf("bytes: Node %q, Go %q", nr, gr)
		}
	}
	// not the first request of the stream: the node's own handler answers (Node: the fixture's echo; Go: scripted's "ok")
	second := "GET /ok HTTP/1.1\r\nhost: x\r\n\r\n"
	wk := "GET /.well-known/libp2p/protocols HTTP/1.1\r\nhost: x\r\n\r\n"
	for _, side := range []struct{ name, addr string }{{"Node", js.Addr()}, {"Go", tcpAddr(gh, "srv")}} {
		rs := ask(side.addr, second, wk)
		b := ""
		if len(rs) == 2 && rs[1] != nil {
			x, _ := io.ReadAll(rs[1].Body)
			b = string(x)
		}
		if len(rs) != 2 || rs[1] == nil || b == "{}" {
			t.Errorf("%s: the well-known path after a first request was answered by the registrar: %v", side.name, rs)
		}
	}
}
