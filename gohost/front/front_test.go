package front

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/pool"
)

func TestHandleOf(t *testing.T) {
	for _, c := range []struct {
		path, handle string
		base         int
		ok           bool
	}{
		{"/@w&x+y%25=%23/a/b", "w&x+y%=#", 14, true},
		{"/@ov/overlay/submit", "ov", 4, true},
		{"/@ov", "ov", 4, true},
		{"/@a%2Fb/x", "a/b", 7, true}, // no instance holds a "/": the lookup answers 404
		{"/@", "", 0, false},
		{"/@/x", "", 0, false},
		{"/x", "", 0, false},
		{"/", "", 0, false},
		{"/@%zz/x", "", 0, false},
	} {
		h, base, ok := handleOf(c.path)
		if h != c.handle || base != c.base || ok != c.ok {
			t.Errorf("%s: %q %d %v", c.path, h, base, ok)
		}
		if ok && base < len(c.path) && c.path[base] != '/' {
			t.Errorf("%s: the route does not start on a /", c.path)
		}
	}
}

// WP-H11: pathOf is the raw target up to "?", as net/http read the request line (httptest.NewRequest
// parses it with http.ReadRequest). old: r.URL.EscapedPath(), what the record held before.
func TestPathOf(t *testing.T) {
	for _, c := range []struct {
		method, target, path, old string
	}{
		{"GET", "/@a|b^c/x|y?q=|", "/@a|b^c/x|y", "/@a%7Cb%5Ec/x%7Cy"},
		{"GET", "/@a/x%7c%41|\u00e9", "/@a/x%7c%41|\u00e9", "/@a/x%7CA%7C%C3%A9"},
		{"GET", "/@a/x%7c%41", "/@a/x%7c%41", "/@a/x%7c%41"},
		{"POST", "/@w&x+y%25=%23/submit", "/@w&x+y%25=%23/submit", "/@w&x+y%25=%23/submit"}, // TestEscapedHandle's handle: as today
		{"GET", "/", "/", "/"},
		{"GET", "/?x=/@a/b", "/", "/"},
		{"GET", "//@a/x", "//@a/x", "//@a/x"},
		{"GET", "http://h:1/@a|b/x?q=/y", "/@a|b/x", "/@a%7Cb/x"},
		{"GET", "HTTP://user@h/@a/x", "/@a/x", "/@a/x"},
		{"GET", "http://h", "", ""},
		{"GET", "http://h?x=/@a/b", "", ""},
		{"GET", "http:/@a/x", "/@a/x", "/@a/x"},
		{"GET", "mailto:x/@a", "", ""},
		{"OPTIONS", "*", "", "*"},
		{"CONNECT", "h:443", "", ""},
		{"CONNECT", "/@a/x", "/@a/x", "/@a/x"},
	} {
		r := httptest.NewRequest(c.method, c.target, nil)
		if got := pathOf(r); got != c.path {
			t.Errorf("%s %s: %q, want %q", c.method, c.target, got, c.path)
		}
		if got := r.URL.EscapedPath(); got != c.old {
			t.Errorf("%s %s: EscapedPath %q, want %q", c.method, c.target, got, c.old)
		}
	}
	// the handle and base on the path as sent
	for _, c := range []struct {
		target, handle string
		base           int
	}{
		{"/@a|b^c/x|y", "a|b^c", 7},
		{"/@a%7Cb/x", "a|b", 7},
		{"/@w&x+y%25=%23/submit", "w&x+y%=#", 14},
		{"http://h/@ov/x", "ov", 4},
	} {
		h, base, ok := handleOf(pathOf(httptest.NewRequest("GET", c.target, nil)))
		if !ok || h != c.handle || base != c.base {
			t.Errorf("%s: %q %d %v", c.target, h, base, ok)
		}
	}
}

func TestQueryOf(t *testing.T) {
	for raw, want := range map[string]string{"": "", "x=1&y=%zz": "?x=1&y=%zz"} {
		got, err := queryOf(&url.URL{RawQuery: raw})
		if err != nil || got != want {
			t.Errorf("%q: %q %v", raw, got, err)
		}
	}
	if got, _ := queryOf(&url.URL{ForceQuery: true}); got != "" {
		t.Errorf("a bare ?: %q", got)
	}
	if _, err := queryOf(&url.URL{RawQuery: "q=\xfe"}); err == nil || err.(*hostError).status != 400 {
		t.Errorf("non-UTF-8: %v", err)
	}
}

func TestHeadersOf(t *testing.T) {
	h := http.Header{}
	h.Add("X-A", "1")
	h.Add("X-A", "2")
	h.Add("Cookie", "a=1")
	h.Add("Cookie", "b=2")
	h.Add("X-Aggregation", "yes")
	got, err := headersOf(h)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"x-a": "1, 2", "cookie": "a=1; b=2", "x-aggregation": "yes"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %v", k, got[k])
		}
	}
	h.Set("X-Bin", "\xff\xfe")
	if _, err := headersOf(h); err == nil || err.(*hostError).status != 400 {
		t.Errorf("non-UTF-8: %v", err)
	}
}

func TestBodyOf(t *testing.T) {
	r := httptest.NewRequest("POST", "/@a/x", bytes.NewReader(make([]byte, 10)))
	if b, err := bodyOf(httptest.NewRecorder(), r, 10); err != nil || len(b) != 10 {
		t.Fatalf("%d %v", len(b), err)
	}
	r = httptest.NewRequest("POST", "/@a/x", bytes.NewReader(make([]byte, 11)))
	if _, err := bodyOf(httptest.NewRecorder(), r, 10); err == nil || err.(*hostError).status != 413 {
		t.Fatalf("%v", err)
	}
}

func newTestFront() *Front { return New(Options{Log: quietLog()}) }

func TestWriteAnswer(t *testing.T) {
	f := newTestFront()
	w := httptest.NewRecorder()
	f.writeAnswer(w, map[string]any{"status": int64(201), "type": "text/plain", "body": []byte("hi"),
		"headers": map[string]any{"X-App": "a", "content-length": "999", "connection": "close", "x-bsv-auth-signature": "s",
			"content-type": "evil", "x-num": int64(1)}})
	if w.Code != 201 || w.Body.String() != "hi" || w.Header().Get("Content-Type") != "text/plain" || w.Header().Get("x-app") != "a" {
		t.Fatalf("%d %q %v", w.Code, w.Body, w.Header())
	}
	for _, k := range []string{"Content-Length", "Connection", "X-Bsv-Auth-Signature", "X-Num"} {
		if w.Header().Get(k) != "" {
			t.Errorf("%s passed", k)
		}
	}
	// no type: no Content-Type, no sniffing
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.writeAnswer(w, map[string]any{"status": int64(200), "body": []byte("<html>")})
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "" {
		t.Errorf("sniffed %q", resp.Header.Get("Content-Type"))
	}
	for _, s := range []int64{99, 100, 600} {
		w := httptest.NewRecorder()
		f.writeAnswer(w, map[string]any{"status": s, "body": []byte("x")})
		if w.Code != 500 {
			t.Errorf("status %d written as %d", s, w.Code)
		}
	}
}

func TestWriteRefusal(t *testing.T) {
	w := httptest.NewRecorder()
	writeRefusal(w, map[string]any{"status": int64(409), "code": "ERR_SPENT", "reason": "spent", "fuel": int64(3)})
	if w.Code != 409 || w.Body.String() != `{"status":"error","code":"ERR_SPENT","description":"spent"}` || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	writeRefusal(w, map[string]any{"status": int64(404), "code": nil, "reason": "no row"})
	if w.Code != 404 || w.Body.String() != `{"status":"error","description":"no row"}` {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	c := testCID()
	writeAccepted(w, "later", c, cid.Undef)
	var b map[string]any
	json.Unmarshal(w.Body.Bytes(), &b)
	if w.Code != 202 || b["status"] != "accepted" || b["entry"] != c.String() || b["thread"] != nil {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// A signed request is refused before anything else: this Front has no pool, store or service, so
// any other call would panic (answered 500 by the recover).
func TestSignedRefusedFirst(t *testing.T) {
	f := newTestFront()
	for _, name := range []string{"X-Bsv-Auth-Nonce", "x-bsv-auth-version"} {
		r := httptest.NewRequest("POST", "/@ov/overlay/submit", strings.NewReader("x"))
		r.Header.Set(name, "1")
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		if w.Code != 401 || !strings.Contains(w.Body.String(), `"code":"ERR_SIGNED"`) {
			t.Fatalf("%s: %d %s", name, w.Code, w.Body)
		}
	}
}

// A panic in the request path is answered 500 and logged; the next request is served.
func TestPanicRecovered(t *testing.T) {
	f := newTestFront() // no Stopped: the instance lookup panics
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		f.ServeHTTP(w, httptest.NewRequest("GET", "/@ov/x", nil))
		if w.Code != 500 || !strings.Contains(w.Body.String(), "ERR_HOST") {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/x", nil)
	req.Host = "127.0.0.1" // WP-H9: a host name (httptest's example.com) would name the instance `example`
	f.ServeHTTP(w, req)
	if w.Code != 404 {
		t.Fatalf("%d", w.Code)
	}
}

// WP-H11: a target with no path (`*`, CONNECT's authority form, an absolute URI with none) names no
// instance: 404 before any store call (this Front has none).
func TestNoPathRefused(t *testing.T) {
	f := newTestFront()
	for _, c := range [][2]string{{"OPTIONS", "*"}, {"CONNECT", "h:443"}, {"GET", "http://h"}, {"GET", "mailto:x/@a"}} {
		w := httptest.NewRecorder()
		f.ServeHTTP(w, httptest.NewRequest(c[0], c[1], nil))
		if w.Code != 404 || !strings.Contains(w.Body.String(), `"code":"ERR_NO_INSTANCE"`) {
			t.Fatalf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
}

// WP-H11: the panic log line names the path as sent.
func TestPanicLogPath(t *testing.T) {
	var buf bytes.Buffer
	f := New(Options{Log: slog.New(slog.NewJSONHandler(&buf, nil))}) // no Stopped: the instance lookup panics
	w := httptest.NewRecorder()
	f.ServeHTTP(w, httptest.NewRequest("GET", "/@ov/x|y^?q", nil))
	var line struct{ Msg, Path string }
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil || w.Code != 500 || line.Msg != "front: a panic in a request" || line.Path != "/@ov/x|y^" {
		t.Fatalf("%d %v %s", w.Code, err, buf.Bytes())
	}
}

// The front's part of the sink (design 2d): an `emit` of a thread's fact `kernel/thread/<thread>`
// wakes the waiter of (handle, that name) once; another handle's, another thread's, an app's fact
// and a notice that is no emit do not; nothing blocks; Stopping ends the waits.
func TestNotices(t *testing.T) {
	f := newTestFront()
	th := testCID()
	k, ch := f.ws.add("a", th)
	defer f.ws.remove(k, ch)
	emit := func(h, name string, thread cid.Cid) pool.Notice {
		return pool.Notice{Op: "emit", V: dagcbor.MustEncode(map[string]any{
			"message":   map[string]any{"kind": "event", "event": name, "app": "kernel", "state": "finished", "update": thread},
			"body":      []byte{},
			"transport": "event",
			"address":   name,
			"place":     map[string]any{"s": int64(3), "i": int64(0), "thread": thread},
		})}
	}
	note := func(h string, thread cid.Cid) {
		f.Notices(h, []pool.Notice{{Op: "emit", V: []byte{0}}, {Op: "failed"}, emit(h, "next/kernel/thread/"+thread.String(), thread), emit(h, threadFact(thread), thread)})
	}
	woken := func() bool {
		select {
		case <-ch:
			return true
		default:
			return false
		}
	}
	note("b", th)
	note("a", testCIDOf("other"))
	if woken() || f.Waiting() != 1 {
		t.Fatal("a notice of another handle or thread reached the waiter")
	}
	note("a", th)
	note("a", th) // again: no waiter, nothing, nothing blocks
	if !woken() || f.Waiting() != 0 {
		t.Fatal("the thread's fact did not wake its waiter")
	}
	if threadFact(th) != "kernel/thread/"+th.String() || !strings.HasPrefix(th.String(), "b") {
		t.Fatalf("the fact's name: %s", threadFact(th))
	}
	f.Stopping()
	select {
	case <-f.ws.stop.Done():
	default:
		t.Fatal("Stopping did not end the waits")
	}
}

func testCID() cid.Cid { return testCIDOf("x") }

func testCIDOf(s string) cid.Cid {
	h, _ := mh.Sum([]byte(s), mh.SHA2_256, -1)
	return cid.NewCidV1(cid.DagCBOR, h)
}

// WP-H9: the handle a Host names: its first label when that is a DNS label; no IP literal, no
// one-label name, no port.
func TestHostHandle(t *testing.T) {
	for host, want := range map[string]string{
		"ov.localhost": "ov", "OV.localhost:8080": "ov", "ov.example.com": "ov", "a-1.b": "a-1", "ov.localhost.": "ov",
		"ov": "", "localhost:80": "", "127.0.0.1": "", "127.0.0.1:8080": "", "[::1]:80": "", "::1": "", "": "",
		"-ov.localhost": "", "ov-.localhost": "", "o_v.localhost": "", "o.v.localhost": "o", strings.Repeat("a", 64) + ".x": "",
		strings.Repeat("a", 63) + ".x": strings.Repeat("a", 63),
	} {
		got, ok := hostHandle(host)
		if got != want || ok != (want != "") {
			t.Errorf("%q: %q %v, want %q", host, got, ok, want)
		}
	}
}

// Design 2c: a COMMIT whose entry is recorded (write 1) and whose processing failed is accepted
// (202, naming the entry), never "send it again"; one that recorded nothing stays 503.
func TestFailedNotProcessed(t *testing.T) {
	f := New(Options{Log: slog.New(slog.NewTextHandler(new(bytes.Buffer), nil))})
	h, _ := mh.Sum([]byte("an entry"), mh.SHA2_256, -1)
	entry := cid.NewCidV1(cid.DagCBOR, h)
	w := httptest.NewRecorder()
	f.failed(w, t.Context(), "a", "the commit", &pool.NotProcessed{Entry: entry, Cause: "Store"})
	var b map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &b); err != nil || w.Code != http.StatusAccepted || b["entry"] != entry.String() {
		t.Fatalf("%d %s %v", w.Code, w.Body, err)
	}
	w = httptest.NewRecorder()
	f.failed(w, t.Context(), "a", "the commit", pool.ErrNotAppended)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
