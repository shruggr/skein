package p2p

// The fetch-failure list (build-fetch-failures.md's table) as Go tests: every failure of a request to a peer is
// that request's error (or its body's) in bounded time, never the process's; the serving side survives garbage,
// resets and clean closes and answers the next request. Against Go peers (a p2p Host serving a scripted handler)
// and raw go-libp2p nodes. After every case: the goroutines and file descriptors back to the test's start within
// 5 s. A panic anywhere fails the run. Loopback only.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/muxer/yamux"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	"github.com/libp2p/go-libp2p/p2p/transport/tcp"
	ma "github.com/multiformats/go-multiaddr"

	"github.com/shruggr/skein/host-go/keys"
)

const bound = 15 * time.Second // every failure below settles well inside this (the connect bound is 10 s)

var keyN struct {
	sync.Mutex
	n int
}

// freshSigner: a master key of its own per host (so no two hosts share a peer ID).
func freshSigner(t *testing.T) *keys.Signer {
	keyN.Lock()
	keyN.n++
	n := keyN.n
	keyN.Unlock()
	return keys.Master(keyOf(t, sha(fmt.Appendf(nil, "ff %d %s", n, t.Name()))))
}

// scripted is the serving side's handler, per path: /ok → "ok"; /hang-request → reads the head, never answers;
// /stream → a head and one chunk, then nothing until the client goes; /reset-req, /close-req → after 3 body
// chunks the stream reset / closed; /reset-resp, /close-resp → a head, one chunk, then the stream reset / closed.
func scripted(seen chan<- string) func(func() []string) http.Handler {
	return func(func() []string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case seen <- r.URL.Path:
			default:
			}
			s := streamOf(r.Context())
			switch r.URL.Path {
			case "/hang-request":
				<-r.Context().Done()
			case "/stream":
				w.Header().Set("content-type", "text/plain")
				_, _ = w.Write([]byte("the first chunk\n"))
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			case "/reset-req", "/close-req":
				buf := make([]byte, 5)
				for i := 0; i < 3; i++ {
					if _, err := io.ReadFull(r.Body, buf); err != nil {
						break
					}
				}
				if r.URL.Path == "/reset-req" {
					_ = s.Reset()
				} else {
					_ = s.Close()
				}
				<-r.Context().Done()
			case "/reset-resp", "/close-resp":
				w.Header().Set("content-length", "1000")
				_, _ = w.Write([]byte("the first chunk\n"))
				w.(http.Flusher).Flush()
				time.Sleep(50 * time.Millisecond)
				if r.URL.Path == "/reset-resp" {
					_ = s.Reset()
				} else {
					_ = s.Close()
				}
				<-r.Context().Done()
			default:
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = w.Write([]byte("ok"))
			}
		})
	}
}

// ffHost is a p2p Host on loopback with one handle declared (and serve as given).
func ffHost(t *testing.T, handle string, serve func(func() []string) http.Handler) *Host {
	s := freshSigner(t)
	h, err := New(Options{Config: loopback(), KeyOf: s.PeerKey, HostKey: s.HostPeerKey(), Serve: serve})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Stop() })
	if err := h.Declare(handle, &InstanceConfig{}); err != nil {
		t.Fatal(err)
	}
	return h
}

func tcpAddr(h *Host, handle string) string {
	for _, a := range h.Addrs(handle) {
		if !strings.Contains(a, "/ws") {
			return a
		}
	}
	return ""
}

// rawNode is a bare go-libp2p node with no /http/1.1 handler.
func rawNode(t *testing.T) (host.Host, string) {
	k, _, _ := crypto.GenerateEd25519Key(nil)
	h, err := libp2p.New(libp2p.Identity(k), libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"), libp2p.Transport(tcp.NewTCPTransport),
		libp2p.Security(noise.ID, noise.New), libp2p.Muxer(yamux.ID, yamux.DefaultTransport), libp2p.DisableRelay())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h, h.Addrs()[0].String() + "/p2p/" + h.ID().String()
}

func nobody(t *testing.T) string {
	k, _, _ := crypto.GenerateEd25519Key(nil)
	id, _ := peer.IDFromPrivateKey(k)
	return id.String()
}

func closedPort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return p
}

func silentServer(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return l.Addr().(*net.TCPAddr).Port
}

// rejects: f's error within `within`, logged.
func rejects(t *testing.T, what string, within time.Duration, f func() error) string {
	t.Helper()
	done := make(chan error, 1)
	t0 := time.Now()
	go func() { done <- f() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("%s: no error", what)
		}
		t.Logf("  %s → %v (%v)", what, err, time.Since(t0).Round(time.Millisecond))
		return err.Error()
	case <-time.After(within):
		t.Fatalf("BOUND: %s did not settle in %v", what, within)
	}
	return ""
}

func get(h *Host, handle, p, path string, ctx context.Context) (*http.Response, error) {
	req, _ := http.NewRequest("GET", path, nil)
	return h.Fetch(ctx, handle, p, req)
}

func getErr(h *Host, handle, p, path string) error {
	res, err := get(h, handle, p, path, context.Background())
	if err != nil {
		return err
	}
	defer res.Body.Close()
	_, err = io.ReadAll(res.Body)
	return err
}

func okText(t *testing.T, h *Host, handle, p string) {
	t.Helper()
	res, err := get(h, handle, p, "/ok", context.Background())
	if err != nil {
		t.Fatalf("the next request: %v", err)
	}
	b, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || string(b) != "ok" {
		t.Fatalf("the next request: %q %v", b, err)
	}
}

// leaks: the case's goroutines and file descriptors are back to where they were at its start within 5 s (after
// its hosts stopped: called last, through t.Cleanup, so it runs after every host's own cleanup).
func leaks(t *testing.T) {
	runtime.GC()
	g0, f0 := runtime.NumGoroutine(), fds()
	t.Cleanup(func() {
		deadline := time.Now().Add(5 * time.Second)
		for {
			g, f := runtime.NumGoroutine(), fds()
			if g <= g0 && f <= f0 {
				t.Logf("  left: goroutines %d (start %d), fds %d (start %d)", g, g0, f, f0)
				return
			}
			if time.Now().After(deadline) {
				buf := make([]byte, 1<<20)
				n := runtime.Stack(buf, true)
				t.Errorf("left after 5 s: goroutines %d (start %d), fds %d (start %d)\n%s", g, g0, f, f0, buf[:n])
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
}

func fds() int {
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0
	}
	return len(es)
}

// warm: go-libp2p's process-wide goroutines (started once, on first use) running before any case's count.
var warmOnce sync.Once

func warm(t *testing.T) {
	warmOnce.Do(func() {
		a := ffHost(t, "warm-a", scripted(nil))
		b := ffHost(t, "warm-b", scripted(nil))
		_ = getErr(b, "warm-b", tcpAddr(a, "warm-a"), "/ok")
		_ = a.Stop()
		_ = b.Stop()
		time.Sleep(time.Second)
	})
}

func TestFetchFailsRefused(t *testing.T) {
	warm(t)
	leaks(t)
	a := ffHost(t, "ask", nil)
	p := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/p2p/%s", closedPort(t), nobody(t))
	rejects(t, "refused", bound, func() error { return getErr(a, "ask", p, "/x") })
	rejects(t, "refused again (the kept client)", bound, func() error { return getErr(a, "ask", p, "/x") })
}

func TestFetchFailsUnreachable(t *testing.T) {
	warm(t)
	leaks(t)
	a := ffHost(t, "ask", nil)
	rejects(t, "no address", bound, func() error { return getErr(a, "ask", nobody(t), "/x") })
	p := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/p2p/%s", silentServer(t), nobody(t))
	rejects(t, "silent (no ctx: the connect bound)", 12*time.Second, func() error { return getErr(a, "ask", p, "/x") })
}

func TestFetchFailsDialAtStop(t *testing.T) {
	warm(t)
	leaks(t)
	a := ffHost(t, "ask", nil)
	p := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/p2p/%s", silentServer(t), nobody(t))
	done := make(chan error, 1)
	go func() { done <- getErr(a, "ask", p, "/x") }()
	time.Sleep(300 * time.Millisecond)
	_ = a.Stop()
	select {
	case err := <-done:
		t.Logf("  the dial at stop → %v", err)
		if err == nil || !strings.Contains(err.Error(), "the node stopped") {
			t.Errorf("want the node stopped: %v", err)
		}
	case <-time.After(bound):
		t.Fatal("the dial did not end at stop")
	}
	rejects(t, "a fetch on a stopped host", bound, func() error { return getErr(a, "ask", p, "/x") })
}

func TestFetchFailsCallerCancelBeforeConnection(t *testing.T) {
	warm(t)
	leaks(t)
	a := ffHost(t, "ask", nil)
	p := fmt.Sprintf("/ip4/127.0.0.1/tcp/%d/p2p/%s", silentServer(t), nobody(t))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rejects(t, "cancelled already", 2*time.Second, func() error { _, err := get(a, "ask", p, "/x", ctx); return err })
	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() { time.Sleep(300 * time.Millisecond); cancel2() }()
	rejects(t, "cancelled during the dial", 2*time.Second, func() error { _, err := get(a, "ask", p, "/x", ctx2); return err })
	_ = a.Stop()
}

func TestFetchFailsCallerCancelDuringRequestAndResponse(t *testing.T) {
	warm(t)
	leaks(t)
	seen := make(chan string, 16)
	b := ffHost(t, "srv", scripted(seen))
	a := ffHost(t, "ask", nil)
	p := tcpAddr(b, "srv")
	okText(t, a, "ask", p)
	<-seen
	// during the request: the head sent, the body still going
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write([]byte("the start of a body")) }()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-seen; cancel() }()
	rejects(t, "cancelled during the request", bound, func() error {
		req, _ := http.NewRequest("POST", "/hang-request", pr)
		_, err := a.Fetch(ctx, "ask", p, req)
		return err
	})
	// during the response body
	ctx2, cancel2 := context.WithCancel(context.Background())
	res, err := get(a, "ask", p, "/stream", ctx2)
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, 16)
	if _, err := io.ReadFull(res.Body, first); err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(100 * time.Millisecond); cancel2() }()
	rejects(t, "cancelled during the response body", bound, func() error { _, err := io.ReadAll(res.Body); return err })
	res.Body.Close()
	okText(t, a, "ask", p)
}

func TestFetchFailsNoHandler(t *testing.T) {
	warm(t)
	leaks(t)
	_, p := rawNode(t)
	a := ffHost(t, "ask", nil)
	e := rejects(t, "no handler for the label", bound, func() error { return getErr(a, "ask", p, "/x") })
	if !strings.Contains(e, "protocols not supported") {
		t.Errorf("want protocols not supported: %s", e)
	}
	rejects(t, "no handler, again", bound, func() error { return getErr(a, "ask", p, "/x") })
}

func TestFetchFailsPeerResetsOrClosesMidRequestAndMidResponse(t *testing.T) {
	warm(t)
	leaks(t)
	seen := make(chan string, 16)
	b := ffHost(t, "srv", scripted(seen))
	a := ffHost(t, "ask", nil)
	p := tcpAddr(b, "srv")
	// mid-request: the whole connection reset while the body is still to come
	pr, pw := io.Pipe()
	defer pw.Close()
	go func() { _, _ = pw.Write([]byte("the start of a body")) }()
	go func() {
		<-seen
		for _, c := range b.Libp2p("srv").Network().Conns() {
			_ = c.Close()
		}
	}()
	rejects(t, "the peer's connection reset mid-request", bound, func() error {
		req, _ := http.NewRequest("POST", "/hang-request", pr)
		res, err := a.Fetch(context.Background(), "ask", p, req)
		if err == nil {
			res.Body.Close()
		}
		return err
	})
	// while the body is being written: the stream reset, then closed cleanly
	for _, path := range []string{"/reset-req", "/close-req"} {
		rejects(t, "the peer "+path+" while the body was being written", bound, func() error {
			req, _ := http.NewRequest("POST", path, trickle(5*time.Second))
			res, err := a.Fetch(context.Background(), "ask", p, req)
			if err != nil {
				return err
			}
			defer res.Body.Close()
			b, err := io.ReadAll(res.Body)
			if err == nil {
				return fmt.Errorf("answered %d %q", res.StatusCode, b)
			}
			return err
		})
	}
	// mid-response: reset, then a clean close (the content-length never reached)
	for _, path := range []string{"/reset-resp", "/close-resp"} {
		e := rejects(t, "the peer "+path, bound, func() error { return getErr(a, "ask", p, path) })
		if path == "/reset-resp" && !strings.Contains(e, "stream reset") {
			t.Errorf("want a reset: %s", e)
		}
	}
	okText(t, a, "ask", p)
}

// trickle is a request body that sends a chunk every 50 ms for d.
func trickle(d time.Duration) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		t0 := time.Now()
		for time.Since(t0) < d {
			if _, err := pw.Write([]byte("more ")); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		_ = pw.Close()
	}()
	return pr
}

func TestFetchFailsPeerStopsMidStreamThenDown(t *testing.T) {
	warm(t)
	leaks(t)
	b := ffHost(t, "srv", scripted(nil))
	a := ffHost(t, "ask", nil)
	p := tcpAddr(b, "srv")
	res, err := get(a, "ask", p, "/stream", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	first := make([]byte, 16)
	if _, err := io.ReadFull(res.Body, first); err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(100 * time.Millisecond); _ = b.Stop() }()
	rejects(t, "the peer stopped mid-stream", bound, func() error { _, err := io.ReadAll(res.Body); return err })
	res.Body.Close()
	rejects(t, "the peer is down", bound, func() error { return getErr(a, "ask", p, "/ok") })
}

// TestFetchFailsRealHostStops: a p2p Host serving an event stream (held open as the host's is) stops; the stream
// ends, the next requests fail (with and without a bound), the asker keeps going.
func TestFetchFailsRealHostStops(t *testing.T) {
	warm(t)
	leaks(t)
	events := func(func() []string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/events/" {
				_, _ = w.Write([]byte("ok"))
				return
			}
			w.Header().Set("content-type", "text/event-stream")
			_, _ = w.Write([]byte(": hello\n\n"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		})
	}
	h1 := ffHost(t, "a", events)
	h2 := ffHost(t, "b", nil)
	if err := h2.Connect(context.Background(), "b", h1.PeerID("a"), h1.Addrs("a")); err != nil {
		t.Fatal(err)
	}
	okText(t, h2, "b", h1.PeerID("a"))
	res, err := get(h2, "b", h1.PeerID("a"), "/events/", context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() { time.Sleep(200 * time.Millisecond); _ = h1.Stop() }()
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(res.Body); done <- err }()
	select {
	case err := <-done:
		t.Logf("  the event stream at the host's stop → %v", err)
	case <-time.After(bound):
		t.Fatal("the event stream did not end")
	}
	res.Body.Close()
	rejects(t, "the host is down", bound, func() error { return getErr(h2, "b", h1.PeerID("a"), "/ok") })
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	rejects(t, "the host is down, with a bound", bound, func() error { _, err := get(h2, "b", h1.PeerID("a"), "/ok", ctx); return err })
}

// TestServerSurvives: raw /http/1.1 streams from a raw node to a serving Host — garbage, an unfinished head then
// close, a reset mid-POST body, a clean connection close mid-request, a reset mid-response, the connection reset
// — and after each the host answers a normal request.
func TestServerSurvives(t *testing.T) {
	warm(t)
	leaks(t)
	b := ffHost(t, "srv", scripted(nil))
	raw, _ := rawNode(t)
	target, _ := ma.NewMultiaddr(tcpAddr(b, "srv"))
	ai, _ := peer.AddrInfoFromP2pAddr(target)
	a := ffHost(t, "ask", nil)
	ok := func(what string) {
		t.Helper()
		if err := getErr(a, "ask", tcpAddr(b, "srv"), "/ok"); err != nil {
			t.Fatalf("%s: the next request: %v", what, err)
		}
	}
	stream := func() network.Stream {
		ctx, cancel := context.WithTimeout(context.Background(), bound)
		defer cancel()
		if err := raw.Connect(ctx, *ai); err != nil {
			t.Fatal(err)
		}
		s, err := raw.NewStream(ctx, ai.ID, HTTPProtocol)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	readSome := func(s network.Stream, d time.Duration) string {
		_ = s.SetReadDeadline(time.Now().Add(d))
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, s)
		return buf.String()
	}
	ok("before")
	s := stream()
	_, _ = s.Write([]byte("\x00\x01\x02 this is not HTTP\r\n\r\n"))
	t.Logf("  garbage → %q", strings.SplitN(readSome(s, time.Second), "\r\n", 2)[0])
	_ = s.Close()
	ok("after garbage")
	s = stream()
	_, _ = s.Write([]byte("GET /ok HTTP/1.1\r\nhost: x"))
	time.Sleep(200 * time.Millisecond)
	_ = s.Close()
	ok("after an unfinished head")
	s = stream()
	_, _ = s.Write([]byte("POST /ok HTTP/1.1\r\nhost: x\r\ncontent-length: 1000\r\n\r\n{\"ver"))
	time.Sleep(300 * time.Millisecond)
	_ = s.Reset()
	ok("after a reset mid-request")
	s = stream()
	_, _ = s.Write([]byte("POST /ok HTTP/1.1\r\nhost: x\r\ncontent-length: 1000\r\n\r\n{\"ver"))
	time.Sleep(300 * time.Millisecond)
	for _, c := range raw.Network().ConnsToPeer(ai.ID) {
		_ = c.Close()
	}
	ok("after a clean close mid-request")
	s = stream()
	_, _ = s.Write([]byte("GET /stream HTTP/1.1\r\nhost: x\r\n\r\n"))
	if got := readSome(s, 500*time.Millisecond); !strings.HasPrefix(got, "HTTP/1.1 200") {
		t.Fatalf("the stream's head: %q", got)
	}
	_ = s.Reset()
	ok("after a reset mid-response")
	s = stream()
	_, _ = s.Write([]byte("GET /stream HTTP/1.1\r\nhost: x\r\n\r\n"))
	readSome(s, 500*time.Millisecond)
	for _, c := range raw.Network().ConnsToPeer(ai.ID) {
		_ = c.CloseWithError(1)
	}
	ok("after the connection was reset")
	s = stream()
	_, _ = s.Write([]byte("GET /ok HTTP/1.1\r\nhost: a b\r\n\r\n"))
	t.Logf("  Host 'a b' → %q", strings.SplitN(readSome(s, time.Second), "\r\n", 2)[0])
	_ = s.Close()
	ok("after Host 'a b'")
}

// TestServerCloseWritesAnAnswerJustEnded (G3-INT): a node's HTTP service, stopped the moment a held answer has been
// ended (the host ends its event streams before its nodes stop, as router.ts shutdown does), writes that answer out
// first — Node's res.end() puts the last bytes on the stream at once; net/http writes them after the handler
// returns — so the peer reads it to its end, never cut (server.close: a short Shutdown before Close). Twenty times
// (without the grace one try in twenty or so was cut: "unexpected EOF").
func TestServerCloseWritesAnAnswerJustEnded(t *testing.T) {
	warm(t)
	for i := 0; i < 20; i++ {
		end := make(chan struct{})
		held := func(func() []string) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("content-type", "text/event-stream")
				w.WriteHeader(200)
				w.(http.Flusher).Flush()
				<-end
				io.WriteString(w, "data: last\n\n")
			})
		}
		b := ffHost(t, "srv", held)
		a := ffHost(t, "ask", nil)
		res, err := get(a, "ask", tcpAddr(b, "srv"), "/events/", context.Background())
		if err != nil {
			t.Fatal(err)
		}
		close(end) // the answer ended (the host's events.stop()), and at once the service stops
		b.mu.Lock()
		n := b.byHandle["srv"]
		b.mu.Unlock()
		_ = n.srv.close()
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		if err != nil || string(body) != "data: last\n\n" {
			t.Fatalf("try %d: the answer ended just before the service stopped: %q, %v (want it whole)", i, body, err)
		}
		_ = a.Stop()
		_ = b.Stop()
	}
}
