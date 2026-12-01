package p2p

// GH8-0 (plan-go-host-g3-g5.md section LP, "The FIRST interop test"): a Go node against the Node host's own
// P2PHost (host-go/fixtures/p2p-peer.ts) on loopback TCP — the same peer IDs for the same key in both key modes;
// real HTTP on /http/1.1 both ways (keep-alive reuse, Content-Length and chunked bodies, the Host header and the
// target unchanged, 4 MiB both ways, resets and cancellation); gossip both ways (interop_gossip_test.go).
//
//   cd host-go && mise exec -- go test ./p2p/ -run Interop -count=3 -v

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/shruggr/skein/host-go/keys"
)

const (
	jsKeyHex = "7171717171717171717171717171717171717171717171717171717171717171"
	goKeyHex = "7272727272727272727272727272727272727272727272727272727272727272"
	mib      = 1 << 20
)

// pattern is the fixture's pattern body: byte i = (i*7 + 3) mod 256, from offset `from`.
func pattern(from, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((from+i)*7 + 3)
	}
	return b
}

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

// TestInteropPeerIDs: for the same key, the Go host's peer key derivation and libp2p key give the peer ID the Node
// host's running node has — master-key and one-key mode, every handle, and the host peer key.
func TestInteropPeerIDs(t *testing.T) {
	handles := []string{"a", "peer", "Alice", " spaced ", "ünïcode", strings.Repeat("ab", 32) + "_0"}
	for _, mode := range []string{"master", "one-key"} {
		t.Run(mode, func(t *testing.T) {
			js := startJS(t, "--key", jsKeyHex, "--mode", mode, "--handle", "peer", "--handles", strings.Join(handles, ","))
			k := keyOf(t, jsKeyHex)
			s := keys.Master(k)
			if mode == "one-key" {
				s = keys.OneKey(k)
			}
			for _, h := range handles {
				if got, want := keys.PeerID(s.PeerKey(h).PubKey()), js.Hello.PeerIDs[h]; got != want {
					t.Errorf("%s %q: Go %s, Node %s", mode, h, got, want)
				}
			}
			if got := keys.PeerID(s.HostPeerKey().PubKey()); got != js.Hello.HostPeerID {
				t.Errorf("%s host peer: Go %s, Node %s", mode, got, js.Hello.HostPeerID)
			}
			// The node a Go host would run for "peer" (libp2pKey of its peer key) IS the Node host's node.
			g := goNode(t, s.PeerKey("peer"))
			if g.ID().String() != js.Hello.NodePeerID || js.Hello.PeerID != js.Hello.NodePeerID {
				t.Errorf("%s: Go node %s, Node node %s (derived %s)", mode, g.ID(), js.Hello.NodePeerID, js.Hello.PeerID)
			}
			if got := PeerHost(js.Hello.NodePeerID); got != js.Hello.PeerHost {
				t.Errorf("%s: PeerHost Go %s, Node %s", mode, got, js.Hello.PeerHost)
			}
			if got := PeerHost(js.Addr()); got != js.Hello.PeerHost {
				t.Errorf("%s: PeerHost of a multiaddr: Go %s, Node %s", mode, got, js.Hello.PeerHost)
			}
			t.Logf("%s: peer %s, host %s: equal", mode, js.Hello.NodePeerID, js.Hello.PeerHost)
		})
	}
}

// httpStreams counts g's open /http/1.1 streams and connections to p.
func httpStreams(g host.Host, p peer.ID) (conns, streams int) {
	for _, c := range g.Network().ConnsToPeer(p) {
		conns++
		for _, s := range c.GetStreams() {
			if s.Protocol() == HTTPProtocol {
				streams++
			}
		}
	}
	return
}

type echoed struct {
	Method  string   `json:"method"`
	URL     string   `json:"url"`
	Host    string   `json:"host"`
	Headers []string `json:"headers"`
	Len     int      `json:"len"`
	SHA256  string   `json:"sha256"`
}

func (e echoed) header(name string) string {
	for i := 0; i+1 < len(e.Headers); i += 2 {
		if strings.EqualFold(e.Headers[i], name) {
			return e.Headers[i+1]
		}
	}
	return ""
}

// TestInteropGoToJS: the Go client (net/http over gostream) asking the Node host's node.
func TestInteropGoToJS(t *testing.T) {
	js := startJS(t, "--key", jsKeyHex, "--mode", "master", "--handle", "peer")
	g := goNode(t, keyOf(t, goKeyHex))
	f := newFetcher(g, nil)
	t.Cleanup(f.close)
	jsID, _ := peer.Decode(js.Hello.NodePeerID)
	at := js.Addr()

	do := func(ctx context.Context, method, target string, body io.Reader, edit func(*http.Request)) (*http.Response, error) {
		req, err := http.NewRequest(method, target, body)
		if err != nil {
			t.Fatal(err)
		}
		if edit != nil {
			edit(req)
		}
		return f.fetch(ctx, at, req)
	}
	echo := func(method, target string, body io.Reader, edit func(*http.Request)) echoed {
		t.Helper()
		res, err := do(context.Background(), method, target, body, edit)
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s %s: %d %v", method, target, res.StatusCode, err)
		}
		var e echoed
		if err := json.Unmarshal(b, &e); err != nil {
			t.Fatalf("%s %s: %q: %v", method, target, b, err)
		}
		return e
	}

	t.Run("b keep-alive: two requests on one stream", func(t *testing.T) {
		e1 := echo("GET", "/echo", nil, nil)
		e2 := echo("GET", "/echo?second", nil, nil)
		if e1.Host != js.Hello.PeerHost || e2.URL != "/echo?second" {
			t.Errorf("host %q (want %q), url %q", e1.Host, js.Hello.PeerHost, e2.URL)
		}
		c, s := httpStreams(g, jsID)
		n := js.Do(t, "streams", map[string]any{"peer": g.ID().String()})
		t.Logf("after two requests: Go side %d connection(s), %d /http/1.1 stream(s); Node side %v / %v", c, s, n["conns"], n["http"])
		if c != 1 || s != 1 || n["conns"] != 1.0 || n["http"] != 1.0 {
			t.Errorf("not one connection with one kept-alive stream: Go %d/%d, Node %v/%v", c, s, n["conns"], n["http"])
		}
	})

	t.Run("c POST with Content-Length and chunked", func(t *testing.T) {
		body := pattern(0, 256*1024)
		e := echo("POST", "/echo", bytes.NewReader(body), nil)
		if e.Len != len(body) || e.SHA256 != sha(body) || e.header("content-length") != "262144" || e.header("transfer-encoding") != "" {
			t.Errorf("content-length POST: %d %s cl=%q te=%q", e.Len, e.SHA256, e.header("content-length"), e.header("transfer-encoding"))
		}
		pr, pw := io.Pipe()
		go func() {
			for i := 0; i < len(body); i += 10000 {
				_, _ = pw.Write(body[i:min(i+10000, len(body))])
			}
			_ = pw.Close()
		}()
		e = echo("POST", "/echo", pr, nil)
		if e.Len != len(body) || e.SHA256 != sha(body) || e.header("transfer-encoding") != "chunked" {
			t.Errorf("chunked POST: %d %s te=%q", e.Len, e.SHA256, e.header("transfer-encoding"))
		}
	})

	t.Run("d the Host header and the target unchanged", func(t *testing.T) {
		e := echo("GET", "/@h/a//b?q=1", nil, func(r *http.Request) { r.Host = "a.x" })
		if e.URL != "/@h/a//b?q=1" || e.Host != "a.x" {
			t.Errorf("arrived %q at host %q", e.URL, e.Host)
		}
		e = echo("GET", "http://b.y/@h/%2Fz?q=%20", nil, nil)
		if e.URL != "/@h/%2Fz?q=%20" || e.Host != "b.y" {
			t.Errorf("a whole URL arrived %q at host %q", e.URL, e.Host)
		}
	})

	big := pattern(0, 4*mib)
	t.Run("e 4 MiB both ways", func(t *testing.T) {
		for _, c := range []struct {
			target string
			close  bool
		}{{"/big", false}, {"/big?chunked=1", false}, {"/big", true}, {"/big?chunked=1", true}} {
			res, err := do(context.Background(), "GET", c.target, nil, func(r *http.Request) { r.Close = c.close })
			if err != nil {
				t.Fatalf("%s: %v", c.target, err)
			}
			b, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil || len(b) != len(big) || !bytes.Equal(b, big) {
				t.Errorf("GET %s (connection: close %v): %d bytes, %v", c.target, c.close, len(b), err)
			} else {
				t.Logf("GET %s (connection: close %v): %d bytes exactly, content-length %d", c.target, c.close, len(b), res.ContentLength)
			}
		}
		e := echo("POST", "/echo", bytes.NewReader(big), nil)
		if e.Len != len(big) || e.SHA256 != sha(big) {
			t.Errorf("POST 4 MiB content-length: %d", e.Len)
		}
		e = echo("POST", "/echo", io.MultiReader(bytes.NewReader(big[:1]), bytes.NewReader(big[1:])), func(r *http.Request) { r.ContentLength = -1 })
		if e.Len != len(big) || e.SHA256 != sha(big) || e.header("transfer-encoding") != "chunked" {
			t.Errorf("POST 4 MiB chunked: %d te=%q", e.Len, e.header("transfer-encoding"))
		}
	})

	t.Run("f the peer resets the stream mid-response; the next request on a new stream", func(t *testing.T) {
		res, err := do(context.Background(), "GET", "/reset-mid", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(res.Body)
		res.Body.Close()
		t.Logf("reset mid-response: read %d bytes, then %v", len(b), err)
		if !errors.Is(err, network.ErrReset) || len(b) < mib || len(b) >= 4*mib {
			t.Errorf("want a reset after 1 MiB: %d bytes, %v", len(b), err)
		}
		e := echo("GET", "/echo?after-reset", nil, nil)
		if e.URL != "/echo?after-reset" {
			t.Errorf("next: %+v", e)
		}
		// the whole connection reset (a crashed peer) mid-response: the read errors; the next on a new connection
		res, err = do(context.Background(), "GET", "/stream", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		first := make([]byte, 16)
		if _, err := io.ReadFull(res.Body, first); err != nil || string(first) != "the first chunk\n" {
			t.Fatalf("first chunk %q %v", first, err)
		}
		js.Do(t, "reset", nil)
		t0 := time.Now()
		_, err = io.ReadAll(res.Body)
		res.Body.Close()
		t.Logf("connection reset mid-response: %v after %v", err, time.Since(t0))
		if err == nil || time.Since(t0) > 5*time.Second {
			t.Errorf("want an error at once: %v after %v", err, time.Since(t0))
		}
		e = echo("GET", "/echo?after-conn-reset", nil, nil)
		if e.URL != "/echo?after-conn-reset" {
			t.Errorf("next: %+v", e)
		}
	})

	t.Run("g the caller's ctx cancelled mid-response unblocks at once", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		res, err := do(ctx, "GET", "/stream", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		first := make([]byte, 16)
		if _, err := io.ReadFull(res.Body, first); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { _, err := io.ReadAll(res.Body); done <- err }()
		time.Sleep(100 * time.Millisecond)
		t0 := time.Now()
		cancel()
		select {
		case err := <-done:
			t.Logf("cancelled: %v after %v", err, time.Since(t0))
			if !errors.Is(err, context.Canceled) {
				t.Errorf("want context.Canceled: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("the read did not unblock in 2 s")
		}
		res.Body.Close()
		// before the response: cancelled while the peer holds the request
		ctx2, cancel2 := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel2()
		pr, pw := io.Pipe()
		defer pw.Close()
		go func() { _, _ = pw.Write([]byte("the start of a body")) }()
		t0 = time.Now()
		_, err = do(ctx2, "POST", "/echo", pr, nil)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(t0) > 2*time.Second {
			t.Errorf("cancelled during the request body: %v after %v", err, time.Since(t0))
		}
		e := echo("GET", "/echo?after-cancel", nil, nil)
		if e.URL != "/echo?after-cancel" {
			t.Errorf("next: %+v", e)
		}
	})
}

// goServer is a Go node serving the test handler on /http/1.1 (serveHTTP).
type goServer struct {
	h         host.Host
	srv       *server
	mu        sync.Mutex
	streams   []string // the stream each request arrived on
	cancelled chan string
}

func startGoServer(t *testing.T) *goServer {
	gs := &goServer{h: goNode(t, keyOf(t, goKeyHex)), cancelled: make(chan string, 8)}
	big := pattern(0, 4*mib)
	// A bare handler (as front.Handler is): net/http's ServeMux would clean `//` with a redirect.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := streamOf(r.Context())
		gs.mu.Lock()
		if s != nil {
			gs.streams = append(gs.streams, s.ID())
		} else {
			gs.streams = append(gs.streams, "")
		}
		gs.mu.Unlock()
		switch r.URL.Path {
		case "/big":
			if r.URL.Query().Get("chunked") == "" {
				w.Header().Set("content-length", strconv.Itoa(len(big)))
			}
			for i := 0; i < len(big); i += 64 * 1024 {
				_, _ = w.Write(big[i:min(i+64*1024, len(big))])
			}
		case "/reset-mid":
			w.Header().Set("content-length", strconv.Itoa(len(big)))
			_, _ = w.Write(big[:mib])
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
			_ = s.Reset()
		case "/stream":
			w.Header().Set("content-type", "text/plain")
			_, _ = w.Write([]byte("the first chunk\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			gs.cancelled <- r.URL.String()
		default:
			b, err := io.ReadAll(r.Body)
			out, _ := json.Marshal(map[string]any{"method": r.Method, "url": r.RequestURI, "host": r.Host, "te": r.TransferEncoding,
				"cl": r.ContentLength, "len": len(b), "sha256": sha(b), "err": fmt.Sprint(err)})
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write(out)
		}
	})
	srv, err := serveHTTP(gs.h, handler)
	if err != nil {
		t.Fatal(err)
	}
	gs.srv = srv
	t.Cleanup(func() { _ = srv.close() })
	return gs
}

func (gs *goServer) addr() string { return gs.h.Addrs()[0].String() + "/p2p/" + gs.h.ID().String() }

// TestInteropJSToGo: the Node host's P2PHost.fetch (undici over a /http/1.1 stream) asking a Go node that serves
// with net/http over gostream.
func TestInteropJSToGo(t *testing.T) {
	gs := startGoServer(t)
	js := startJS(t, "--key", jsKeyHex, "--mode", "one-key", "--handle", "peer")
	goID := gs.h.ID().String()
	js.Do(t, "connect", map[string]any{"peer": goID, "addrs": []string{gs.addr()}})
	fetch := func(args map[string]any) map[string]any {
		t.Helper()
		args["peer"] = goID
		return js.Do(t, "fetch", args)
	}
	echo := func(args map[string]any) map[string]any {
		t.Helper()
		r := fetch(args)
		if r["status"] != 200.0 {
			t.Fatalf("%v: %v", args, r)
		}
		var e map[string]any
		if err := json.Unmarshal([]byte(fmt.Sprint(r["text"])), &e); err != nil {
			t.Fatalf("%v: %v", r, err)
		}
		return e
	}

	t.Run("two sequential requests on one stream", func(t *testing.T) {
		gs.mu.Lock()
		gs.streams = nil
		gs.mu.Unlock()
		e1 := echo(map[string]any{"url": "/echo"})
		e2 := echo(map[string]any{"url": "/echo?second"})
		gs.mu.Lock()
		ss := append([]string(nil), gs.streams...)
		gs.mu.Unlock()
		n := js.Do(t, "streams", map[string]any{"peer": goID})
		c, s := httpStreams(gs.h, peer.ID(mustDecode(t, js.Hello.NodePeerID)))
		t.Logf("streams the two requests arrived on: %v; Go side %d connection(s), %d /http/1.1 stream(s); Node side %v / %v", ss, c, s, n["conns"], n["http"])
		if len(ss) != 2 || ss[0] != ss[1] || ss[0] == "" || n["http"] != 1.0 || s != 1 || c != 1 {
			t.Errorf("not one kept-alive stream: %v, Node %v, Go %d/%d", ss, n, c, s)
		}
		if e1["host"] != PeerHost(goID) || e2["url"] != "/echo?second" {
			t.Errorf("default host %v (want %s), url %v", e1["host"], PeerHost(goID), e2["url"])
		}
	})

	t.Run("POST with Content-Length and chunked; the Host header and the target unchanged", func(t *testing.T) {
		body := pattern(0, 256*1024)
		e := echo(map[string]any{"url": "/echo", "method": "POST", "size": len(body)})
		if e["len"] != float64(len(body)) || e["sha256"] != sha(body) || e["cl"] != float64(len(body)) || e["te"] != nil {
			t.Errorf("content-length POST: %v", e)
		}
		e = echo(map[string]any{"url": "/echo", "method": "POST", "size": len(body), "chunked": true})
		if e["len"] != float64(len(body)) || e["sha256"] != sha(body) || fmt.Sprint(e["te"]) != "[chunked]" {
			t.Errorf("chunked POST: %v", e)
		}
		e = echo(map[string]any{"url": "http://a.x/@h/a//b?q=1"})
		if e["url"] != "/@h/a//b?q=1" || e["host"] != "a.x" {
			t.Errorf("arrived %v at %v", e["url"], e["host"])
		}
	})

	t.Run("4 MiB both ways", func(t *testing.T) {
		want := sha(pattern(0, 4*mib))
		for _, c := range []map[string]any{{"url": "/big"}, {"url": "/big?chunked=1"}, {"url": "/big", "close": true}} {
			r := fetch(c)
			if r["status"] != 200.0 || r["len"] != float64(4*mib) || r["sha256"] != want {
				t.Errorf("GET %v: %v %v %v %v", c, r["status"], r["len"], r["bodyError"], r["error"])
			} else {
				t.Logf("GET %v: %v bytes exactly", c, r["len"])
			}
		}
		for _, chunked := range []bool{false, true} {
			e := echo(map[string]any{"url": "/echo", "method": "POST", "size": 4 * mib, "chunked": chunked})
			if e["len"] != float64(4*mib) || e["sha256"] != want {
				t.Errorf("POST 4 MiB chunked=%v: %v", chunked, e)
			}
		}
	})

	t.Run("a Go-side Reset mid-response; the next request succeeds", func(t *testing.T) {
		r := fetch(map[string]any{"url": "/reset-mid"})
		t.Logf("Node side: status %v, %v bytes, then %v", r["status"], r["len"], r["bodyError"])
		if !strings.Contains(fmt.Sprint(r["bodyError"]), "terminated") {
			t.Errorf("want undici's body to reject terminated: %v", r)
		}
		if e := echo(map[string]any{"url": "/echo?after-reset"}); e["url"] != "/echo?after-reset" {
			t.Errorf("next: %v", e)
		}
	})

	t.Run("the Node caller aborts mid-response; the Go handler sees it; the next request succeeds", func(t *testing.T) {
		r := fetch(map[string]any{"url": "/stream", "abortAfter": 1})
		t.Logf("Node side: %v after %v ms", r["aborted"], r["abortMs"])
		if !strings.Contains(fmt.Sprint(r["aborted"]), "AbortError") {
			t.Errorf("want an AbortError: %v", r)
		}
		select {
		case u := <-gs.cancelled:
			t.Logf("the Go handler's context ended (%s)", u)
		case <-time.After(5 * time.Second):
			t.Error("the Go handler never saw the client go")
		}
		if e := echo(map[string]any{"url": "/echo?after-abort"}); e["url"] != "/echo?after-abort" {
			t.Errorf("next: %v", e)
		}
	})
}

func mustDecode(t testing.TB, s string) peer.ID {
	id, err := peer.Decode(s)
	if err != nil {
		t.Fatal(err)
	}
	return id
}
