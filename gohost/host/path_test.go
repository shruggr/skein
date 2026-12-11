package host

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
)

// raw: one HTTP/1.1 request written byte for byte on a TCP connection to the host (Go's client
// would re-encode the target itself), and its answer.
func (v *env) raw(method, target string, body []byte) reply {
	v.t.Helper()
	c, err := net.Dial("tcp", v.h.Addr().String())
	if err != nil {
		v.t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := fmt.Fprintf(c, "%s %s HTTP/1.1\r\nHost: example.com\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", method, target, len(body), body); err != nil {
		v.t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		v.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		v.t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, b}
}

// logged: the payload of every request h admitted (its admitting steps' — `kernel.commit` — stored
// request records), newest first.
func (v *env) logged(h string) []map[string]any {
	t := v.t
	t.Helper()
	var out []map[string]any
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		rows := okv(t)(c.Op("events", map[string]any{"name": "kernel/step"})).([]any)
		for i := len(rows) - 1; i >= 0; i-- {
			st := rows[i].(map[string]any)["record"].(map[string]any)
			k := okv(t)(c.Op("get", st["kernel"].(cid.Cid))).(map[string]any)
			if rc, ok := k["request"].(cid.Cid); ok && k["method"] == "kernel.commit" {
				rec := okv(t)(c.Op("get", rc)).(map[string]any)
				out = append(out, rec["payload"].(map[string]any))
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// WP-H11: the record's path is the path as the client sent it (and signed it), over real HTTP with
// the request line written raw. `|` and `^` (which r.URL.EscapedPath re-encodes as %7C and %5E),
// a lower-case escape and an escaped letter (neither decoded nor re-encoded), raw UTF-8; the
// absolute form (the path without scheme and authority); a handle written with an escape (the
// handle unescaped, the base counted on the path as sent); `*`, CONNECT's authority form and an
// absolute URI with no path name no instance; a path that is not UTF-8 text is refused as a query that is not is.
func TestPathAsSent(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("app", true)
		for _, c := range []struct {
			target, path, query, route string
		}{
			{"/@app/echo/x|y^z%7c%41é?q=1|2", "/@app/echo/x|y^z%7c%41é", "?q=1|2", "/echo/x|y^z%7c%41é"},
			{"http://elsewhere.example:8080/@app/echo/abs|^?", "/@app/echo/abs|^", "", "/echo/abs|^"},
			{"/@ap%70/echo/h|^", "/@ap%70/echo/h|^", "", "/echo/h|^"},
		} {
			r := v.raw("POST", c.target, []byte("hi"))
			if r.status != 200 {
				t.Fatalf("%s: %s", c.target, r)
			}
			m, err := dagcbor.Map(r.body)
			if err != nil || m["path"] != c.route {
				t.Fatalf("%s: the route the handler got: %v %v", c.target, m, err)
			}
			p := v.logged("app")[0]
			if p["path"] != c.path || p["query"] != c.query || p["method"] != "POST" {
				t.Fatalf("%s: the logged record: path %q query %q method %v; want %q %q", c.target, p["path"], p["query"], p["method"], c.path, c.query)
			}
		}
		n := len(v.logged("app"))
		// `OPTIONS *` is answered by net/http itself (200, no body) and never reaches the front.
		if r := v.raw("OPTIONS", "*", nil); r.status != 200 || len(r.body) != 0 {
			t.Fatal(r)
		}
		wantErr(t, v.raw("GET", "*", nil), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.raw("CONNECT", "example.com:443", nil), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.raw("POST", "http://example.com", nil), 404, "ERR_NO_INSTANCE")
		wantErr(t, v.raw("POST", "/@app/echo/\xff", nil), 400, "ERR_BAD_REQUEST")
		if len(v.logged("app")) != n {
			t.Fatal("a refused request was logged")
		}
	})
}
