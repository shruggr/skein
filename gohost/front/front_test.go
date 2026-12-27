package front

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ipfs/go-cid"
	mh "github.com/multiformats/go-multihash"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
	"github.com/shruggr/skein/gohost/store"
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
	got, err := headersOf(h, "Names.Example:8082")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"x-a": "1, 2", "cookie": "a=1; b=2", "x-aggregation": "yes", "host": "Names.Example:8082"}
	if len(got) != len(want) {
		t.Fatalf("%v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %v", k, got[k])
		}
	}
	// no host named: no `host`
	if got, err := headersOf(h, ""); err != nil || len(got) != 3 {
		t.Errorf("no host: %v %v", got, err)
	}
	// the request's own host is the one, whatever the header map holds
	h.Set("Host", "other.example")
	if got, err := headersOf(h, "names.example"); err != nil || got["host"] != "names.example" {
		t.Errorf("a Host in the header map: %v %v", got, err)
	}
	h.Del("Host")
	if _, err := headersOf(h, "\xff.example"); err == nil || err.(*hostError).status != 400 {
		t.Errorf("a non-UTF-8 host: %v", err)
	}
	h.Set("X-Bin", "\xff\xfe")
	if _, err := headersOf(h, "names.example"); err == nil || err.(*hostError).status != 400 {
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
			"content-type": "evil", "x-num": int64(1)}}, false)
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
		f.writeAnswer(w, map[string]any{"status": int64(200), "body": []byte("<html>")}, false)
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
		f.writeAnswer(w, map[string]any{"status": s, "body": []byte("x")}, false)
		if w.Code != 500 {
			t.Errorf("status %d written as %d", s, w.Code)
		}
	}
}

// A kernel answer carrying a brc104 signature part (a handled thread's answer to a request through
// the brc104 door), written over HTTP: the part rendered as the six x-bsv-auth-* headers, all from
// the part (your-nonce the part's yourNonce); no part: written plain; a part of another shape: 500,
// plain. A carrier that is not HTTP (render false, ServeRecord): not rendered.
func TestWriteAnswerSigned(t *testing.T) {
	f := newTestFront()
	id := bytes.Repeat([]byte{2}, 33)
	part := map[string]any{"scheme": "brc104", "version": "0.1", "identityKey": id, "nonce": "rn", "yourNonce": "theirs",
		"requestId": "rid", "signature": []byte{0x30, 1}}
	w := httptest.NewRecorder()
	f.writeAnswer(w, map[string]any{"status": int64(200), "type": "text/plain", "body": []byte("hi"), "signature": part}, true)
	want := map[string]string{"X-Bsv-Auth-Version": "0.1", "X-Bsv-Auth-Identity-Key": hex.EncodeToString(id), "X-Bsv-Auth-Nonce": "rn",
		"X-Bsv-Auth-Your-Nonce": "theirs", "X-Bsv-Auth-Request-Id": "rid", "X-Bsv-Auth-Signature": "3001"}
	for k, v := range want {
		if w.Header().Get(k) != v {
			t.Errorf("%s = %q, want %q", k, w.Header().Get(k), v)
		}
	}
	if w.Code != 200 || w.Body.String() != "hi" {
		t.Fatalf("%d %q", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	f.writeAnswer(w, map[string]any{"status": int64(200), "body": []byte("hi")}, true)
	if w.Code != 200 || w.Header().Get("X-Bsv-Auth-Signature") != "" {
		t.Fatalf("no part: %d %v", w.Code, w.Header())
	}
	w = httptest.NewRecorder()
	f.writeAnswer(w, map[string]any{"status": int64(200), "body": []byte("hi"), "signature": map[string]any{"sender": id}}, true)
	if w.Code != 500 || w.Header().Get("X-Bsv-Auth-Signature") != "" {
		t.Fatalf("a part of another shape: %d %v", w.Code, w.Header())
	}
	w = httptest.NewRecorder()
	f.writeAnswer(w, map[string]any{"status": int64(200), "body": []byte("hi"), "signature": part}, false)
	if w.Code != 200 || w.Header().Get("X-Bsv-Auth-Signature") != "" {
		t.Fatalf("plain: %d %v", w.Code, w.Header())
	}
}

// The host only routes: a request with x-bsv-auth-* headers is not refused or read by the front;
// it goes on to the instance as any request does (this Front has no Stopped: the lookup panics,
// answered 500 by the recover — the front refused nothing before it).
func TestSignedNotRefused(t *testing.T) {
	f := newTestFront()
	for _, name := range []string{"X-Bsv-Auth-Nonce", "x-bsv-auth-version"} {
		r := httptest.NewRequest("POST", "/@ov/overlay/submit", strings.NewReader("x"))
		r.Header.Set(name, "1")
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		if w.Code != 500 || !strings.Contains(w.Body.String(), `"code":"ERR_HOST"`) {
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

// WP-H11: the panic log line names the path as sent; the request's own line follows it.
func TestPanicLogPath(t *testing.T) {
	var buf bytes.Buffer
	f := New(Options{Log: slog.New(slog.NewJSONHandler(&buf, nil))}) // no Stopped: the instance lookup panics
	w := httptest.NewRecorder()
	f.ServeHTTP(w, httptest.NewRequest("GET", "/@ov/x|y^?q", nil))
	log := buf.String()
	dec := json.NewDecoder(&buf)
	for _, msg := range []string{"front: a panic in a request", "request"} {
		var line struct{ Msg, Path string }
		if err := dec.Decode(&line); err != nil || w.Code != 500 || line.Msg != msg || line.Path != "/@ov/x|y^" {
			t.Fatalf("%s: %d %v %s", msg, w.Code, err, log)
		}
	}
	if dec.More() {
		t.Fatalf("more than two lines: %s", log)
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

// A write that recorded nothing is 503 (send it again): pool.ErrNotAppended as the front answers it,
// and a request whose admitting write the store fails (its job's one write: Pool.Enter answers
// ErrNotAppended), nothing of it written.
func TestFailedNotAppended(t *testing.T) {
	f := New(Options{Log: slog.New(slog.NewTextHandler(new(bytes.Buffer), nil))})
	w := httptest.NewRecorder()
	f.failed(w, "a", "the commit", pool.ErrNotAppended)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	f, s, _ := waitFrontOn(t, enginetest.Backends()[0])
	s.mu.Lock()
	s.fail = 1 // the request's admitting write
	s.mu.Unlock()
	w = serve(f, "/ping")
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"code":"ERR_NOT_APPENDED"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	entries := func() int {
		n := 0
		if err := f.o.Pool.View(t.Context(), "a", func(v store.View) error {
			rs, err := store.Under(v, "kernel/request/ping")
			n = len(rs)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := entries(); n != 0 {
		t.Fatalf("a failed write recorded the request: %d entries", n)
	}
	// Sent again: recorded once.
	if w := serve(f, "/ping"); w.Code != 200 || entries() != 1 {
		t.Fatalf("sent again: %d %s; %d entries", w.Code, w.Body, entries())
	}
}

// 7.3-9 NO 202 ANYWHERE: no source file of the front writes 202 / StatusAccepted — a committed
// request is answered with its thread's answer, or a plain error (504 ERR_TIMEOUT past a set wait,
// 503 ERR_STOPPING), never "accepted".
func TestNo202(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("the front's sources: %v %v", files, err)
	}
	re := regexp.MustCompile(`StatusAccepted|\b202\b|"accepted"`)
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n++
		for i, line := range strings.Split(string(b), "\n") {
			if re.MatchString(line) {
				t.Errorf("%s:%d: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
	if n < 5 {
		t.Fatalf("read %d source files", n)
	}
}
