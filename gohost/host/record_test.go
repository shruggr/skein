package host

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/testsupport/chaintest"
)

// rawAt: one HTTP/1.1 request written byte for byte (Host host, the headers hs and Content-Length
// when there is a body: exactly what net/http hands the front), and its answer.
func (v *env) rawAt(method, target, host string, hs map[string]string, body []byte) reply {
	v.t.Helper()
	c, err := net.Dial("tcp", v.h.Addr().String())
	if err != nil {
		v.t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(30 * time.Second))
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\n", method, target, host)
	for k, x := range hs {
		fmt.Fprintf(&b, "%s: %s\r\n", k, x)
	}
	if body != nil {
		fmt.Fprintf(&b, "Content-Length: %d\r\n", len(body))
	}
	b.WriteString("\r\n")
	if _, err := io.WriteString(c, b.String()+string(body)); err != nil {
		v.t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		v.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		v.t.Fatal(err)
	}
	return reply{resp.StatusCode, resp.Header, out}
}

// handIn: rec handed to the front as a carrier other than HTTP would: the instance by InstanceOf
// over host and rec.Path, the answer into a recorder.
func (v *env) handIn(host string, rec front.Record) reply {
	v.t.Helper()
	h, base, ok := v.h.Front().InstanceOf(host, rec.Path)
	if !ok {
		v.t.Fatalf("%s %s names no instance", host, rec.Path)
	}
	w := httptest.NewRecorder()
	v.h.Front().ServeRecord(context.Background(), w, h, base, rec)
	return reply{w.Code, w.Header(), w.Body.Bytes()}
}

// headerSet: the answer's headers but net/http's own (Date, Content-Length), the BRC-104 reply's,
// the CORS ones (H2: ServeHTTP's, an HTTP carrier's like Date), and a key with no value
// (writeAnswer's "no Content-Type", which net/http does not write).
func headerSet(h http.Header) string {
	var out []string
	for k, vs := range h {
		lk := strings.ToLower(k)
		if len(vs) == 0 || lk == "date" || lk == "content-length" || strings.HasPrefix(lk, "x-bsv-auth") || strings.HasPrefix(lk, "access-control-") {
			continue
		}
		out = append(out, lk+": "+strings.Join(vs, ", "))
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func sameAnswer(t testing.TB, what string, http, rec reply) {
	t.Helper()
	if http.status != rec.status || !bytes.Equal(http.body, rec.body) || headerSet(http.header) != headerSet(rec.header) {
		t.Fatalf("%s: over HTTP %d %q\n%s\nhanded in %d %q\n%s", what, http.status, http.body, headerSet(http.header), rec.status, rec.body, headerSet(rec.header))
	}
}

// H1, H2: a record handed in answers as the same request over HTTP: a read, a READY commit, the
// kernel's refusal, the host's 404, an instance named by host name, the wait for a thread's fact, a
// submit to the fixture app, and the text refusals; the two logged /ping records are the same record.
func TestServeRecordSame(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		{
			v := newEnv(t, b, opt{answerWait: 20 * time.Second})
			v.app("app", true)
			cbor := map[string]string{"Content-Type": "application/cbor"}
			for _, c := range []struct {
				what, method, target, host string
				hs                         map[string]string
				body                       []byte
				rec                        front.Record
			}{
				{"read", "GET", "/@app/read?x=1", "example.com", nil, nil,
					front.Record{Method: "GET", Path: "/@app/read", Query: "?x=1"}},
				{"ready", "POST", "/@app/ping", "example.com", cbor, []byte("hi"),
					front.Record{Method: "POST", Path: "/@app/ping", Headers: map[string]string{"content-type": "application/cbor", "content-length": "2"}, Body: []byte("hi")}},
				{"refused", "GET", "/@app/nope", "example.com", nil, nil,
					front.Record{Method: "GET", Path: "/@app/nope"}},
				{"no instance", "GET", "/@ghost/read", "example.com", nil, nil,
					front.Record{Method: "GET", Path: "/@ghost/read"}},
				{"host name", "GET", "/read", "app.localhost", nil, nil,
					front.Record{Method: "GET", Path: "/read"}},
				{"path text", "GET", "/@app/read/\xff", "example.com", nil, nil,
					front.Record{Method: "GET", Path: "/@app/read/\xff"}},
				{"header text", "GET", "/@app/read", "example.com", map[string]string{"X-Bin": "\xff"}, nil,
					front.Record{Method: "GET", Path: "/@app/read", Headers: map[string]string{"x-bin": "\xff"}}},
			} {
				sameAnswer(t, c.what, v.rawAt(c.method, c.target, c.host, c.hs, c.body), v.handIn(c.host, c.rec))
			}
			// The two /ping commits logged the same record (newest first).
			var pings []map[string]any
			for _, p := range v.logged("app") {
				if p["path"] == "/@app/ping" {
					pings = append(pings, p)
				}
			}
			if len(pings) != 2 || !bytes.Equal(dagcbor.MustEncode(pings[0]), dagcbor.MustEncode(pings[1])) {
				t.Fatalf("the logged /ping records: %v", pings)
			}
			// The wait for the thread's fact: /await rests until a /ping; once over HTTP, once handed in.
			await := func(send func() reply) reply {
				got := make(chan reply, 1)
				go func() { got <- send() }()
				deadline := time.Now().Add(10 * time.Second)
				for v.h.Front().Waiting() == 0 && time.Now().Before(deadline) {
					time.Sleep(20 * time.Millisecond)
				}
				if r := v.post("/@app/ping", []byte("w")); r.status != 200 {
					t.Fatal(r)
				}
				select {
				case r := <-got:
					return r
				case <-time.After(15 * time.Second):
					t.Fatal("the awaiting request was not answered")
				}
				return reply{}
			}
			overHTTP := await(func() reply { return v.rawAt("POST", "/@app/await", "example.com", nil, []byte{}) })
			handed := await(func() reply {
				return v.handIn("example.com", front.Record{Method: "POST", Path: "/@app/await", Headers: map[string]string{"content-length": "0"}})
			})
			if m, err := dagcbor.Map(handed.body); err != nil || m["woke"] == nil {
				t.Fatalf("await: %s", handed)
			}
			sameAnswer(t, "await", overHTTP, handed)
			// A submit to the fixture app (the chain's CHECK and the joined COMMIT): each with its own
			// spend, both answered {txid}.
			v.txstatus("ts")
			f := v.chain.Fund(2)
			v.headers(v.chain.Mine(f))
			t1, t2 := v.chain.Spend(f, 0, 900, nil), v.chain.Spend(f, 1, 900, nil)
			s1, s2 := chaintest.BEEF(t, t1), chaintest.BEEF(t, t2)
			overHTTP = v.rawAt("POST", "/@ts/txstatus/submit", "example.com", nil, s1)
			handed = v.handIn("example.com", front.Record{Method: "POST", Path: "/@ts/txstatus/submit", Headers: map[string]string{"content-length": fmt.Sprint(len(s2))}, Body: s2})
			for i, x := range []struct {
				r  reply
				id string
			}{{overHTTP, t1.TxID().String()}, {handed, t2.TxID().String()}} {
				if m, err := dagcbor.Map(x.r.body); x.r.status != 200 || err != nil || m["txid"] != x.id {
					t.Fatalf("submit %d: %s", i, x.r)
				}
			}
		}
	})
}

// held: an http.RoundTripper that, once hold is set, keeps every request but the handshake and
// sends it nowhere (the client gets an error): a signed request made and not sent. Until then it
// keeps the headers of the last answer to a request that is not the handshake, as they came over
// the wire (go-sdk's client does not hand the BRC-104 reply headers on).
type held struct {
	mu   sync.Mutex
	hold bool
	got  []sent
	last http.Header
	base http.RoundTripper
}

func (h *held) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	hold := h.hold && !strings.HasSuffix(r.URL.Path, "/.well-known/auth")
	h.mu.Unlock()
	if !hold {
		resp, err := h.base.RoundTrip(r)
		if err == nil && !strings.HasSuffix(r.URL.Path, "/.well-known/auth") {
			h.mu.Lock()
			h.last = resp.Header.Clone()
			h.mu.Unlock()
		}
		return resp, err
	}
	var b []byte
	if r.Body != nil {
		b, _ = io.ReadAll(r.Body)
	}
	h.mu.Lock()
	h.got = append(h.got, sent{r.Method, r.URL.String(), r.Header.Clone(), b})
	h.mu.Unlock()
	return nil, errors.New("held")
}

// signedRecord: what a carrier does with a signed request before ServeRecord — the signature
// gathered by the host's module, the session gate passed — and the Record.
func (v *env) signedRecord(t testing.TB, s sent, gate bool) (string, front.Record) {
	t.Helper()
	u, err := url.Parse(s.url)
	if err != nil {
		t.Fatal(err)
	}
	hs := map[string]string{}
	for k, vs := range s.header {
		hs[strings.ToLower(k)] = strings.Join(vs, ", ")
	}
	req, err := v.h.au.Request(context.Background(), hs)
	if err != nil || req.Refused != nil {
		t.Fatalf("gathering: %v %+v", err, req.Refused)
	}
	h, _, _ := v.h.Front().InstanceOf(u.Host, u.EscapedPath())
	if gate {
		if _, out := v.h.Sessions().Take(h, req.Session, req.Peer, req.Nonce); out != auth.Live {
			t.Fatalf("the session gate: %v", out)
		}
	}
	q := ""
	if u.RawQuery != "" {
		q = "?" + u.RawQuery
	}
	return u.Host, front.Record{Method: s.method, Path: u.EscapedPath(), Query: q, Headers: hs, Body: s.body, Signature: req.Signature}
}

// H1: a signed record handed in is checked by the kernel. The answers equal the HTTP answers to the
// same routes before signing; the door names brc104 and the client's key; a signature that does
// not verify gets the kernel's 401 and nothing is logged; the same record handed in again (no gate)
// gets the kernel's 409 (its replay map).
func TestServeRecordSigned(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		tr := &held{base: dialer(v.h.Addr().String())}
		c := &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(tr), authhttp.WithoutLogging())}
		read := c.fetch(t, "GET", v.at("appa", "/read"), "", nil)
		read.header = tr.last
		ping := c.fetch(t, "POST", v.at("appa", "/ping"), "application/octet-stream", []byte("hi"))
		ping.header = tr.last
		if read.status != 200 || ping.status != 200 || !signedReply(read) || !signedReply(ping) {
			t.Fatalf("over HTTP: %s %s", read, ping)
		}
		tr.mu.Lock()
		tr.hold = true
		tr.mu.Unlock()
		for _, r := range []struct{ method, path, ctype string }{{"GET", "/read", ""}, {"POST", "/ping", "application/octet-stream"}} {
			o := &authhttp.SimplifiedFetchRequestOptions{Method: r.method}
			if r.method == "POST" {
				o.Body = []byte("hi")
				o.Headers = map[string]string{"content-type": r.ctype}
			}
			if _, err := c.af.Fetch(context.Background(), v.at("appa", r.path), o); err == nil {
				t.Fatal("a held request was answered")
			}
		}
		if len(tr.got) < 2 {
			t.Fatalf("held %d requests", len(tr.got))
		}
		hostR, recR := v.signedRecord(t, tr.got[0], true)
		hostP, recP := v.signedRecord(t, tr.got[1], true)
		sameAnswer(t, "signed read", read, v.handIn(hostR, recR))

		// A signature that does not verify (the read's, on the /ping record): the kernel's 401.
		tip := v.tipOf("appa")
		bad := recP
		sp, _ := dagcbor.Map(recP.Signature)
		sr, _ := dagcbor.Map(recR.Signature)
		sp["signature"] = sr["signature"]
		bad.Signature = dagcbor.MustEncode(sp)
		r := v.handIn(hostP, bad)
		wantErr(t, r, 401, "ERR_AUTH_FAILED")
		if v.tipOf("appa") != tip {
			t.Fatal("a record whose signature does not verify was logged")
		}

		sameAnswer(t, "signed ping", ping, v.handIn(hostP, recP))
		d := v.tipEntry("appa")["door"].(map[string]any)
		if d["scheme"] != "brc104" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
			t.Fatalf("door %v", d)
		}
		// Again, past no gate: the kernel's replay map refuses it.
		r = v.handIn(hostP, recP)
		wantErr(t, r, 409, "ERR_REPLAYED")
		if _, _, desc := hostErr(t, r); !strings.Contains(desc, "admitted already") {
			t.Fatalf("not the kernel's refusal: %s", r)
		}
	})
}
