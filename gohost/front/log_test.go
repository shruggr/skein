package front

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// bufLog: a logger of JSON lines into the buffer.
func bufLog() (*slog.Logger, *bytes.Buffer) {
	buf := new(bytes.Buffer)
	return slog.New(slog.NewJSONHandler(buf, nil)), buf
}

// logLine: a log line's fields.
type logLine struct {
	Level, Msg, Method, Host, Path, Handle string
	Status                                 int
	Bytes, Duration                        int64
}

// logLines: the lines written since the last call.
func logLines(t *testing.T, buf *bytes.Buffer) []logLine {
	t.Helper()
	var out []logLine
	for dec := json.NewDecoder(buf); ; {
		var l logLine
		err := dec.Decode(&l)
		if errors.Is(err, io.EOF) {
			buf.Reset()
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, l)
	}
}

// checkLine: l is the request line of r, answered as w holds, naming handle.
func checkLine(t *testing.T, l logLine, r *http.Request, path, handle string, status int, w *httptest.ResponseRecorder) {
	t.Helper()
	want := logLine{Level: "INFO", Msg: "request", Method: r.Method, Host: r.Host, Path: path, Handle: handle,
		Status: status, Bytes: int64(w.Body.Len()), Duration: l.Duration}
	if l != want || l.Duration <= 0 {
		t.Errorf("the line %+v, want %+v", l, want)
	}
}

// Every request ServeHTTP answers is one `request` line: the host's own answers, the card, a
// preflight, and a panic's 500 (after the panic's own line).
func TestRequestLog(t *testing.T) {
	log, buf := bufLog()
	f := New(Options{Log: log, MaxBody: 4,
		Stopped: func(h string) bool {
			if h == "boom" {
				panic("the lookup")
			}
			return h != "a"
		},
		Card: func(_ context.Context, h string) (Card, error) { return Card{Handle: h}, nil }})
	for _, c := range []struct {
		name, method, host, target, body string
		path, handle                     string
		status                           int
		before                           []string // the lines before the request's
	}{
		{"the card", "GET", "127.0.0.1:1", "/@a/.well-known/skein?x=1", "", "/@a/.well-known/skein", "a", 200, nil},
		{"by host name", "GET", "a.localhost:1", "/.well-known/skein", "", "/.well-known/skein", "a", 200, nil},
		{"no instance named", "GET", "127.0.0.1:1", "/x", "", "/x", "", 404, nil},
		{"a stopped instance", "POST", "127.0.0.1:1", "/@gone/x%7c|", "", "/@gone/x%7c|", "gone", 404, nil},
		{"a body too large", "POST", "127.0.0.1:1", "/@a/x", "12345", "/@a/x", "a", 413, nil},
		{"a preflight", "OPTIONS", "a.localhost", "/x", "", "/x", "", 204, nil},
		{"a panic", "GET", "127.0.0.1:1", "/@boom/x", "", "/@boom/x", "boom", 500, []string{"front: a panic in a request"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(c.method, c.target, strings.NewReader(c.body))
			r.Host = c.host
			if c.method == "OPTIONS" {
				r.Header.Set("Access-Control-Request-Method", "POST")
			}
			w := httptest.NewRecorder()
			f.ServeHTTP(w, r)
			ls := logLines(t, buf)
			if w.Code != c.status || len(ls) != len(c.before)+1 {
				t.Fatalf("%d %s; the lines: %+v", w.Code, w.Body, ls)
			}
			for i, msg := range c.before {
				if ls[i].Msg != msg {
					t.Errorf("line %d: %+v", i, ls[i])
				}
			}
			checkLine(t, ls[len(ls)-1], r, c.path, c.handle, c.status, w)
		})
	}
}

// The same over a real pool: a handled request, the kernel's refusal, and a request whose client
// leaves while it waits for its thread (nothing written: status 0). A record that is no HTTP request
// (ServeRecord) has no line.
func TestRequestLogKernel(t *testing.T) {
	f, fs, ik := waitFrontOn(t, enginetest.Backends()[0])
	log, buf := bufLog()
	f.log = log
	for _, c := range []struct {
		path   string
		status int
	}{{"/@a/ping", 200}, {"/@a/rooted", 401}} {
		r := httptest.NewRequest("POST", c.path, nil)
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		ls := logLines(t, buf)
		if w.Code != c.status || len(ls) != 1 {
			t.Fatalf("%s: %d %s; the lines: %+v", c.path, w.Code, w.Body, ls)
		}
		checkLine(t, ls[0], r, c.path, "a", c.status, w)
	}

	w := httptest.NewRecorder()
	f.ServeRecord(t.Context(), w, "a", 0, Record{Method: "POST", Path: "/ping", Body: []byte("record")})
	if ls := logLines(t, buf); w.Code != 200 || len(ls) != 0 {
		t.Fatalf("ServeRecord: %d %s; the lines: %+v", w.Code, w.Body, ls)
	}

	st, release := signingThread(t, f, fs, ik)
	defer release()
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	r := httptest.NewRequest("POST", "/@a/awaitthread-open", bytes.NewReader(st.Bytes())).WithContext(ctx)
	w = httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); f.ServeHTTP(w, r) }()
	until(t, "the request waiting", func() bool { return f.Waiting() == 1 })
	leave()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("the request outlived its client")
	}
	ls := logLines(t, buf)
	if len(ls) != 1 {
		t.Fatalf("the lines: %+v", ls)
	}
	checkLine(t, ls[0], r, "/@a/awaitthread-open", "a", 0, w)
}

// No line holds a request's query, a header's value or its body: a request with x-bsv-auth-* headers,
// authorization, a query and a body, answered by the host and by the kernel.
func TestRequestLogHoldsNoSecrets(t *testing.T) {
	f, _, _ := waitFrontOn(t, enginetest.Backends()[0])
	var buf bytes.Buffer
	f.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	for _, target := range []string{"/@a/ping", "/@a/rooted", "/@gone/x"} {
		buf.Reset()
		r := httptest.NewRequest("POST", target+"?token=SECRET-query", strings.NewReader("SECRET-body"))
		for _, k := range []string{"version", "identity-key", "nonce", "your-nonce", "request-id", "signature"} {
			r.Header.Set("x-bsv-auth-"+k, "SECRET-"+k)
		}
		r.Header.Set("authorization", "Bearer SECRET-authorization")
		f.ServeHTTP(httptest.NewRecorder(), r)
		got := buf.String()
		t.Log(got)
		if strings.Count(got, "msg=request ") != 1 || !strings.Contains(got, " path="+target+" ") {
			t.Fatalf("%s: not one request line: %s", target, got)
		}
		for _, s := range []string{"SECRET", "token", "x-bsv-auth"} {
			if strings.Contains(strings.ToLower(got), strings.ToLower(s)) {
				t.Errorf("%s: the log holds %q: %s", target, s, got)
			}
		}
	}
}
