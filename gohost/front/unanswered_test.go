package front

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// No request ends with nothing written: net/http would send an empty 200 for it.

// checkError: an answer in the host's error shape.
func checkError(t *testing.T, status int, body []byte, want int, code string) {
	t.Helper()
	var e errorBody
	if err := json.Unmarshal(body, &e); err != nil || status != want || e.Status != "error" || e.Code != code || e.Description == "" {
		t.Fatalf("%d %q, want %d %s", status, body, want, code)
	}
}

// exchange: raw sent on a connection to addr — with half, its sending half closed once half returned —
// and the answer.
func exchange(t *testing.T, addr net.Addr, raw string, half func()) (int, []byte) {
	t.Helper()
	c, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := io.WriteString(c, raw); err != nil {
		t.Fatal(err)
	}
	if half != nil {
		half()
		if err := c.(*net.TCPConn).CloseWrite(); err != nil {
			t.Fatal(err)
		}
	}
	b, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("%v, after %q", err, b)
	}
	head, body, _ := bytes.Cut(b, []byte("\r\n\r\n"))
	f := strings.Fields(string(head))
	if len(f) < 2 {
		t.Fatalf("no answer: %q", b)
	}
	status := 0
	json.Unmarshal([]byte(f[1]), &status)
	return status, body
}

// A body that does not arrive whole, over real connections with a server's ReadTimeout (what bounds
// body reads on a host: host.Server): too slow is 408; cut short and framed wrong are 400.
func TestBodyNotRead(t *testing.T) {
	log, buf := bufLog()
	f := New(Options{Log: log, Stopped: func(string) bool { return false }})
	s := httptest.NewUnstartedServer(f)
	s.Config.ReadTimeout = 300 * time.Millisecond
	s.Start()
	const head = "POST /@a/x HTTP/1.1\r\nHost: 127.0.0.1\r\n"
	type answer struct {
		status int
		code   string
	}
	want := []answer{{408, "ERR_BODY_TIMEOUT"}, {408, "ERR_BODY_TIMEOUT"}, {400, "ERR_BAD_REQUEST"}, {400, "ERR_BAD_REQUEST"}}
	for i, c := range []struct {
		raw  string
		half func()
	}{
		{head + "Content-Length: 10\r\n\r\nabc", nil},                  // slow
		{head + "Transfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n", nil}, // slow, chunked
		{head + "Content-Length: 10\r\n\r\nabc", func() {}},            // cut short
		{head + "Transfer-Encoding: chunked\r\n\r\nzz\r\n", nil},       // framed wrong
	} {
		status, body := exchange(t, s.Listener.Addr(), c.raw, c.half)
		checkError(t, status, body, want[i].status, want[i].code)
	}
	s.Close() // every handler returned: every line written
	ls := logLines(t, buf)
	if len(ls) != len(want) {
		t.Fatalf("the lines: %+v", ls)
	}
	for i, l := range ls {
		if l.Status != want[i].status {
			t.Errorf("line %d: %+v", i, l)
		}
	}
}

// A client that closes its sending half while its request waits for its thread (net/http ends the
// request's context) still reads an answer: 500.
func TestHalfClosedWhileWaiting(t *testing.T) {
	f, fs, ik := waitFrontOn(t, enginetest.Backends()[0])
	st, release := signingThread(t, f, fs, ik)
	defer release()
	s := httptest.NewServer(f)
	defer s.Close()
	var raw bytes.Buffer
	r, err := http.NewRequest("POST", s.URL+"/@a/awaitthread-open", bytes.NewReader(st.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Write(&raw); err != nil {
		t.Fatal(err)
	}
	status, body := exchange(t, s.Listener.Addr(), raw.String(), func() {
		until(t, "the request waiting", func() bool { return f.Waiting() == 1 })
	})
	checkError(t, status, body, 500, "ERR_HOST")
	if !strings.Contains(string(body), "was recorded") {
		t.Fatalf("%s", body)
	}
}

// A request whose client's side ended before the kernel answered it, and the card's: 500, by
// ServeHTTP and ServeRecord alike.
func TestCanceledBeforeAnswer(t *testing.T) {
	f, _, _ := waitFrontOn(t, enginetest.Backends()[0])
	f.o.Card = func(ctx context.Context, _ string) (Card, error) { return Card{}, ctx.Err() }
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// The job of a request that writes starts nothing once its context is done.
	for _, r := range []*http.Request{
		httptest.NewRequest("POST", "/@a/ping", nil),
		httptest.NewRequest("GET", "/@a/.well-known/skein", nil),
	} {
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r.WithContext(ctx))
		checkError(t, w.Code, w.Body.Bytes(), 500, "ERR_HOST")
	}
	w := httptest.NewRecorder()
	f.ServeRecord(ctx, w, "a", 0, Record{Method: "POST", Path: "/ping"})
	checkError(t, w.Code, w.Body.Bytes(), 500, "ERR_HOST")
}

// The last guard: a flow that returned with nothing written is answered 500 and logged, and the
// request's line shows 500; one that wrote is left as it is.
func TestUnansweredGuard(t *testing.T) {
	log, buf := bufLog()
	f := New(Options{Log: log})
	rec := httptest.NewRecorder()
	w := &tracked{ResponseWriter: rec}
	f.unanswered(w, "/x")
	f.logged(w, httptest.NewRequest("GET", "/x", nil), "/x", time.Now())
	checkError(t, rec.Code, rec.Body.Bytes(), 500, "ERR_HOST")
	ls := logLines(t, buf)
	if len(ls) != 2 || ls[0].Level != "ERROR" || ls[0].Path != "/x" || ls[1].Msg != "request" || ls[1].Status != 500 {
		t.Fatalf("the lines: %+v", ls)
	}
	rec = httptest.NewRecorder()
	w = &tracked{ResponseWriter: rec}
	w.WriteHeader(http.StatusNoContent)
	f.unanswered(w, "/x")
	if rec.Code != 204 || rec.Body.Len() != 0 || len(logLines(t, buf)) != 0 {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

// bodyOf's every failure is a *hostError (serve writes it).
func TestBodyOfErrors(t *testing.T) {
	r := httptest.NewRequest("POST", "/", io.MultiReader(strings.NewReader("a"), errReader{errors.New("broken")}))
	_, err := bodyOf(httptest.NewRecorder(), r, 10)
	if he, ok := err.(*hostError); !ok || he.status != 400 {
		t.Fatalf("%v", err)
	}
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
