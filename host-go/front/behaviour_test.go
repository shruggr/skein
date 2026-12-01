package front

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
)

// What the vectors do not reach: the host stopping, the held answer on a node's interface, the listener, the
// handler's own branches. Each the Node behaviour the cited line has.

func simpleHost(t *testing.T) *fakeHost {
	d := sha256.Sum256([]byte("gh6 test key: master"))
	k, _ := ec.PrivateKeyFromHex(hex.EncodeToString(d[:]))
	s := keys.Master(k)
	id := s.Identity("a")
	return &fakeHost{rows: []hostdb.Row{{Handle: "a", Status: "enabled", Identity: &id}}, origin: "http://127.0.0.1:8100", signer: s, stopping: make(chan struct{})}
}

func get(t *testing.T, f *Front, method, host, target string, on Interface) Response {
	u, err := ParseURL(host, target)
	if err != nil {
		t.Fatal(err)
	}
	return f.Dispatch(context.Background(), Request{Method: method, URL: u, Headers: map[string]string{}}, on)
}

// router.ts:1889 / door.ts:147: the host stopping answers a new request 503 + retry-after 5; the event index
// 503 without it (:1524).
func TestStopping(t *testing.T) {
	h := simpleHost(t)
	f := New(h, Options{Events: streamsFor()})
	close(h.stopping)
	r := get(t, f, "POST", "127.0.0.1:8100", "/@a/x", nil)
	if r.Status != 503 || r.Headers["retry-after"] != "5" || !strings.Contains(string(r.Body), `"code":"ERR_UNAVAILABLE","description":"the host is shutting down"`) {
		t.Errorf("forward while stopping: %d %v %s", r.Status, r.Headers, r.Body)
	}
	r = get(t, f, "GET", "127.0.0.1:8100", "/@a/events/", nil)
	if r.Status != 503 || r.Headers["retry-after"] != "" {
		t.Errorf("events while stopping: %d %v %s", r.Status, r.Headers, r.Body)
	}
}

// router.ts:1891, :1903: a load that fails and a carry that fails are 503 ERR_UNAVAILABLE with the text.
func TestUnavailable(t *testing.T) {
	h := simpleHost(t)
	f := New(h, Options{})
	h.hydrateErr = errors.New("the kernel's worker is gone")
	r := get(t, f, "GET", "127.0.0.1:8100", "/@a/x", nil)
	if r.Status != 503 || string(r.Body) != `{"status":"error","code":"ERR_UNAVAILABLE","description":"the kernel's worker is gone"}` {
		t.Errorf("hydrate: %d %s", r.Status, r.Body)
	}
	h.hydrateErr = nil
	h.carryFn = func(string, machine.Arrival) (door.Outcome, error) {
		return door.Outcome{}, errors.New("the kernel's worker exited (1)")
	}
	r = get(t, f, "GET", "127.0.0.1:8100", "/@a/x", nil)
	if r.Status != 503 || string(r.Body) != `{"status":"error","code":"ERR_UNAVAILABLE","description":"the kernel's worker exited (1)"}` {
		t.Errorf("carry: %d %s", r.Status, r.Body)
	}
}

type heldHost struct{ *fakeHost }

func (h heldHost) HeldAnswer(_ context.Context, _ string, body []byte) []byte {
	return append([]byte("held:"), body...)
}

// Rule 10 on every interface (router.ts:1904-1905): the answer goes through HeldAnswer on a node's connection
// as on the listener.
func TestHeldOnEveryInterface(t *testing.T) {
	h := simpleHost(t)
	f := New(heldHost{h}, Options{})
	for _, on := range []Interface{nil, nodeOn{"a"}} {
		r := get(t, f, "GET", "127.0.0.1:8100", "/@a/x", on)
		if !strings.HasPrefix(string(r.Body), "held:") {
			t.Errorf("on %v: %s", on, r.Body)
		}
	}
	// a node that does not carry the instance: 404 naming it, nothing carried
	r := get(t, f, "GET", "127.0.0.1:8100", "/@a/x", nodeOn{"b"})
	if r.Status != 404 || string(r.Body) != `{"status":"error","code":"ERR_NOT_FOUND","description":"no instance a on this node"}` {
		t.Errorf("not here: %d %s", r.Status, r.Body)
	}
}

// Arcade's webhook (router.ts:1864-1868): a POST goes to the broadcaster; another method is 404 "no <method>
// <path>". DIFFERENCE (recorded): with no broadcaster Node answers any method "this host has no Arcade"; the
// Go front can tell only for a POST (Host.Callback's false).
type arcHost struct{ *fakeHost }

func (h arcHost) Callback(headers map[string]string, body []byte) (door.HTTPAnswer, bool) {
	return door.JSON(200, door.Obj{{K: "ok", V: true}}), true
}

func TestArcCallback(t *testing.T) {
	f := New(arcHost{simpleHost(t)}, Options{})
	if r := get(t, f, "POST", "127.0.0.1:8100", "/arc/callback", nil); r.Status != 200 {
		t.Errorf("POST: %d %s", r.Status, r.Body)
	}
	if r := get(t, f, "GET", "127.0.0.1:8100", "/arc/callback", nil); r.Status != 404 || string(r.Body) != `{"status":"error","code":"ERR_NOT_FOUND","description":"no GET /arc/callback"}` {
		t.Errorf("GET: %d %s", r.Status, r.Body)
	}
	f = New(simpleHost(t), Options{})
	if r := get(t, f, "GET", "127.0.0.1:8100", "/arc/callback", nil); r.Status != 404 {
		t.Errorf("GET, no broadcaster: %d %s (Node: this host has no Arcade)", r.Status, r.Body)
	}
}

func rawHTTP(t *testing.T, addr, req string) (*http.Response, string) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write([]byte(req))
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

// The handler (router.ts:1914-1953) through Listen: CORS on every answer, OPTIONS 200, a URL that does not
// parse → 400 ERR_BAD_REQUEST (the planner's ruling on build-G3 F3: the client's error, before routing), no Host → 127.0.0.1:<port>, a status Node's writeHead refuses → 500
// with Node's text, an AppRead's held stream, and the IPv6 listener on the first one's port.
func TestHandler(t *testing.T) {
	h := simpleHost(t)
	h.carryFn = func(_ string, a machine.Arrival) (door.Outcome, error) {
		if strings.HasSuffix(a.Request["payload"].(map[string]any)["path"].(string), "/weird") {
			return door.Outcome{Kind: "read", Answer: &machine.Answer{Status: 70000, Body: []byte("x")}}, nil
		}
		return door.Outcome{Kind: "read", Answer: &machine.Answer{Status: 200, Body: []byte(a.Request["payload"].(map[string]any)["path"].(string))}}, nil
	}
	ticks := 0
	f := New(h, Options{AppRead: func(ctx context.Context, handle, route string, u *URL, req Request) (*Response, error) {
		if route != "/stream" {
			return nil, nil
		}
		return &Response{Status: 200, Headers: map[string]string{"content-type": "text/event-stream"}, Stream: func(send func(string), end func()) func() {
			send("one\n")
			go func() { send("two\n"); end() }()
			return func() { ticks++ }
		}}, nil
	}})
	var lines []string
	s, err := f.Listen(0, nil, func(l string) { lines = append(lines, l) })
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close(context.Background())
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port))

	resp, body := rawHTTP(t, addr, "OPTIONS /@a/x HTTP/1.1\r\nHost: x\r\n\r\n")
	if resp.StatusCode != 200 || resp.Header.Get("access-control-allow-origin") != "*" || resp.Header.Get("access-control-expose-headers") != "*" || body != "" {
		t.Errorf("OPTIONS: %d %v %q", resp.StatusCode, resp.Header, body)
	}
	resp, body = rawHTTP(t, addr, "GET /@a/x HTTP/1.0\r\n\r\n")
	if resp.StatusCode != 200 || body != "/@a/x" || resp.Header.Get("access-control-allow-methods") != "*" {
		t.Errorf("no Host: %d %q", resp.StatusCode, body)
	}
	resp, body = rawHTTP(t, addr, "GET /.well-known/skein-host HTTP/1.0\r\n\r\n")
	if body != `{"origin":"http://127.0.0.1:8100","domain":"localhost"}` {
		t.Errorf("skein-host: %q", body)
	}
	resp, body = rawHTTP(t, addr, "GET /x HTTP/1.1\r\nHost: a:99999\r\n\r\n")
	if resp.StatusCode != 400 || body != `{"status":"error","code":"ERR_BAD_REQUEST","description":"the request's Host makes no URL"}` || resp.Header.Get("access-control-allow-origin") != "*" {
		t.Errorf("a URL that does not parse: %d %q", resp.StatusCode, body)
	}
	resp, body = rawHTTP(t, addr, "GET /x HTTP/1.1\r\nHost: a%zz\r\nAccept: text/event-stream\r\n\r\n")
	if resp.StatusCode != 400 || body != `{"status":"error","code":"ERR_BAD_REQUEST","description":"the request's Host makes no URL"}` {
		t.Errorf("an event stream whose Host makes no URL: %d %q", resp.StatusCode, body)
	}
	resp, body = rawHTTP(t, addr, "GET /@a/weird HTTP/1.1\r\nHost: x\r\n\r\n")
	if resp.StatusCode != 500 || body != `{"status":"error","code":"ERR_INTERNAL","description":"Invalid status code: 70000"}` {
		t.Errorf("status 70000: %d %q", resp.StatusCode, body)
	}
	resp, body = rawHTTP(t, addr, "GET /@a/stream HTTP/1.1\r\nHost: x\r\n\r\n")
	if resp.StatusCode != 200 || body != "one\ntwo\n" || resp.Header.Get("content-type") != "text/event-stream" {
		t.Errorf("a held stream: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if c, err := net.Dial("tcp", net.JoinHostPort("::1", strconv.Itoa(s.Port))); err == nil {
		c.Close()
	} else if len(lines) == 0 {
		t.Errorf("::1 neither listened nor logged: %v", err)
	}
	// the second listener on a port taken: logged, not fatal; the first on a port taken: the error
	s2, err := f.Listen(s.Port, []string{"127.0.0.2", "127.0.0.1"}, func(l string) { lines = append(lines, l) })
	if err == nil {
		defer s2.Close(context.Background())
		if !strings.Contains(strings.Join(lines, "\n"), "not listening on 127.0.0.1: ") {
			t.Errorf("lines %q", lines)
		}
	}
	if _, err := f.Listen(s.Port, nil, nil); err == nil {
		t.Error("the first listener on a taken port listened")
	}
	time.Sleep(10 * time.Millisecond)
}
