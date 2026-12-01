package front

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/shruggr/skein/host-go/internal/js"
)

// The URL, the URI components and the wire against Node (fixtures/url-vectors.ts → testdata/front).

func load(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../testdata/front", name))
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings host-go/fixtures/%s)", err, map[bool]string{true: "front-vectors.ts", false: "url-vectors.ts"}[strings.HasPrefix(name, "routing") || strings.HasPrefix(name, "flow") || strings.HasPrefix(name, "reads")])
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

// fromU16: a string written as its UTF-16 code units (hex, 4 digits each).
func fromU16(t *testing.T, h string) string {
	t.Helper()
	b, err := hex.DecodeString(h)
	if err != nil {
		t.Fatal(err)
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = uint16(b[2*i])<<8 | uint16(b[2*i+1])
	}
	return string(utf16.Decode(u))
}

func TestURL(t *testing.T) {
	var v struct {
		URLs []struct {
			HostU16, TargetU16                             string
			OK                                             bool
			Href, URLHost, Hostname, Pathname, Search, Err string
			Params                                         [][2]string
		} `json:"urls"`
		Origins []struct {
			Origin, Hostname, Error string
			OK                      bool
		}
	}
	b, _ := os.ReadFile("../testdata/front/url.json")
	var raw struct {
		URLs []map[string]any `json:"urls"`
	}
	load(t, "url.json", &v)
	_ = json.Unmarshal(b, &raw)
	n := 0
	for i, c := range raw.URLs {
		host, target := fromU16(t, c["hostU16"].(string)), fromU16(t, c["targetU16"].(string))
		u, err := ParseURL(host, target)
		what := fmt.Sprintf("%q + %q", host, target)
		if ok, _ := c["ok"].(bool); !ok {
			if err == nil {
				t.Errorf("%s: parsed (%s), Node: %v", what, u.Href, c["error"])
			} else if err.Error() != c["error"] {
				t.Errorf("%s: %v, Node: %v", what, err, c["error"])
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v, Node: %s", what, err, c["href"])
			continue
		}
		got := map[string]string{"href": u.Href, "urlHost": u.Host, "hostname": u.Hostname, "pathname": u.Pathname, "search": u.Search}
		for k, g := range got {
			if g != c[k] {
				t.Errorf("%s: %s %q, Node %q", what, k, g, c[k])
			}
		}
		// the params, in order: the query decoded again (url.Values keeps no order)
		var want [][2]string
		for _, p := range c["params"].([]any) {
			kv := p.([]any)
			want = append(want, [2]string{kv[0].(string), kv[1].(string)})
		}
		gotP := formURLDecode(strings.TrimPrefix(u.Search, "?"))
		if len(gotP) != len(want) || (len(want) > 0 && !reflect.DeepEqual(gotP, want)) {
			t.Errorf("%s: params %q, Node %q", what, gotP, want)
		}
		for _, kv := range want {
			if u.Query.Get(kv[0]) != firstOf(want, kv[0]) {
				t.Errorf("%s: Query.Get(%q)", what, kv[0])
			}
		}
		_ = i
		n++
	}
	for _, o := range v.Origins {
		u, err := parseAbsolute(o.Origin)
		if !o.OK {
			if err == nil {
				t.Errorf("origin %q parsed, Node refused", o.Origin)
			}
			continue
		}
		if err != nil || u.Hostname != o.Hostname {
			t.Errorf("origin %q: %v %v, Node %q", o.Origin, u, err, o.Hostname)
		}
	}
	t.Logf("%d URLs (+ %d refusals) and %d origins equal", n, len(raw.URLs)-n, len(v.Origins))
}

func firstOf(kvs [][2]string, k string) string {
	for _, kv := range kvs {
		if kv[0] == k {
			return kv[1]
		}
	}
	return ""
}

func TestURIComponents(t *testing.T) {
	var dec []struct {
		InU16, OutU16, Error string
		OK                   bool
	}
	load(t, "decode.json", &dec)
	for _, c := range dec {
		in := fromU16(t, c.InU16)
		got, err := js.DecodeURIComponent(in)
		if !c.OK {
			if err == nil || err.Error() != c.Error {
				t.Errorf("decodeURIComponent(%q) = %q, %v; Node: %s", in, got, err, c.Error)
			}
		} else if err != nil || got != fromU16(t, c.OutU16) {
			t.Errorf("decodeURIComponent(%q) = %q, %v; Node %q", in, got, err, fromU16(t, c.OutU16))
		}
	}
	var params []struct {
		SearchU16 string
		Params    [][2]string
	}
	load(t, "params.json", &params)
	for _, c := range params {
		s := fromU16(t, c.SearchU16)
		got := formURLDecode(strings.TrimPrefix(s, "?"))
		var want [][2]string
		for _, kv := range c.Params {
			want = append(want, [2]string{fromU16(t, kv[0]), fromU16(t, kv[1])})
		}
		if len(got) != len(want) || len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("URLSearchParams(%q) = %q; Node %q", s, got, want)
		}
	}
	var trims []struct{ InU16, OutU16 string }
	load(t, "trim.json", &trims)
	for _, c := range trims {
		if got := js.Trim(fromU16(t, c.InU16)); got != fromU16(t, c.OutU16) {
			t.Errorf("trim(%q) = %q", fromU16(t, c.InU16), got)
		}
	}
	t.Logf("%d decodeURIComponent, %d URLSearchParams, %d trim equal", len(dec), len(params), len(trims))
}

// TestWire: the raw requests of the wire corpus sent to a Go net/http server whose handler answers as
// the Node fixture's did: the method, the target (latin1), HeaderMap (+ host, transfer-encoding: the two Go's
// server keeps out of http.Header, as Handler adds them), the body, and the URL the handler would build.
// Where Go's server refuses a request Node's takes (or the reverse) the difference is listed (transport).
func TestWire(t *testing.T) {
	var cases []struct {
		Name, Request string
		Status        int
		Answer        *struct {
			Method, URLU16 string
			Headers        map[string]string
			Body           string
			URL            map[string]any
		}
	}
	load(t, "wire.json", &cases)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h := requestHeaders(r)
		target := Latin1(r.RequestURI)
		host, ok := h["host"]
		if !ok {
			host = "127.0.0.1:1"
		}
		var url map[string]any
		if u, err := ParseURL(host, target); err != nil {
			url = map[string]any{"ok": false, "error": err.Error()}
		} else {
			url = map[string]any{"ok": true, "hostname": u.Hostname, "pathname": u.Pathname, "search": u.Search}
		}
		out, _ := json.Marshal(map[string]any{"method": r.Method, "target": target, "headers": h, "body": hex.EncodeToString(body), "url": url})
		w.Header().Set("content-type", "application/json")
		w.Write(out)
	})}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.Serve(ln)
	defer srv.Close()
	same, differ := 0, []string{}
	for _, c := range cases {
		req, _ := hex.DecodeString(c.Request)
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		conn.Write(req)
		conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		for err == nil && resp.StatusCode == 100 {
			resp, err = http.ReadResponse(br, nil)
		}
		status := 0
		var got map[string]any
		if err == nil {
			status = resp.StatusCode
			b, _ := io.ReadAll(resp.Body)
			if status == 200 {
				json.Unmarshal(b, &got)
			}
		}
		conn.Close()
		if status != c.Status {
			differ = append(differ, fmt.Sprintf("%s: Go %d, Node %d", c.Name, status, c.Status))
			continue
		}
		if c.Answer == nil || c.Name == asterisk {
			same++
			continue
		}
		want := map[string]string{}
		for k, v := range c.Answer.Headers {
			want[k] = fromU16(t, v)
		}
		gh := map[string]string{}
		hm, _ := got["headers"].(map[string]any)
		for k, v := range hm {
			gh[k] = v.(string)
		}
		if !reflect.DeepEqual(gh, want) && !knownHeaderDifference[c.Name] {
			t.Errorf("%s: headers\n Go   %q\n Node %q", c.Name, gh, want)
		}
		if got["method"] != c.Answer.Method || got["target"] != fromU16(t, c.Answer.URLU16) || got["body"] != c.Answer.Body {
			t.Errorf("%s: method/target/body %v %q %v; Node %v %q %v", c.Name, got["method"], got["target"], got["body"], c.Answer.Method, fromU16(t, c.Answer.URLU16), c.Answer.Body)
		}
		gj, _ := json.Marshal(got["url"])
		wj, _ := json.Marshal(c.Answer.URL)
		if !bytes.Equal(gj, wj) {
			t.Errorf("%s: url %s, Node %s", c.Name, gj, wj)
		}
		same++
	}
	t.Logf("wire: %d requests equal (status, method, target, headerMap, body, URL); transport differences (the server's own refusals):", same)
	for _, d := range differ {
		t.Logf("  %s", d)
	}
	if !reflect.DeepEqual(differ, knownWireDifferences) {
		t.Errorf("transport differences %d, recorded %d: %q", len(differ), len(knownWireDifferences), differ)
	}
}

// knownWireDifferences: the requests one server refuses and the other takes (before any handler runs).
var knownWireDifferences = []string{
	"two Host headers: Go 400, Node 200",
	"latin1 bytes in a value and the target: Go 200, Node 400",
	"Host with a space: Go 400, Node 200",
	"Host with latin1: Go 400, Node 200",
	"obs-fold: Go 200, Node 400",
	"a percent escape that is bad: Go 400, Node 200",
	"unicode-ish target bytes: Go 200, Node 400",
	"lower-case method: Go 200, Node 400",
}

// knownHeaderDifference: an absolute-form target — Go's server takes the request's host from the target and
// drops the Host header, Node keeps the Host header; the URL either builds is "Invalid URL" (a 400 ERR_BAD_REQUEST from both: build-G3 F3 ruling).
var knownHeaderDifference = map[string]bool{"absolute-form target": true}

// asterisk: Go's server answers OPTIONS * itself (200, no handler: no CORS headers); Node hands it to the
// handler (200 with the CORS headers). The same status.
const asterisk = "asterisk"
