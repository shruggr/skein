package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// plan-ka-brc104 (7.1, 7.3 items 1, 6, 7): a brc104 request's answer is signed by the kernel's call
// `brc104.sign` to the host's signer (auth.Signer on the host's sessions). The host builds its pool
// itself (no hook on pool.Config.BRC104), so these tests see the call where the host lets a test
// in: the engine runtime (Config.Runtime). signTrace wraps the kernel's import skein_peer.request
// and skein_peer.take: each `brc104.sign` call is kept with what the kernel handed the signer and
// what the signer answered (or the error text the kernel got). Test only.

// brcCall: one `brc104.sign` call: the kernel's {session, peer, request_id, status, headers, body},
// and the signer's {version, identityKey, nonce, signature} (nil: it failed; why: its text).
type brcCall struct {
	in  map[string]any
	out map[string]any
	why string
}

// signSeen: what every runtime of one env saw (shared across restarts), and a gate on one wallet
// frame: the kernel's `wallet` request carrying exactly `frame` waits (reached closed) until
// release is closed — a signing thread's one step held mid-step.
type signSeen struct {
	mu      sync.Mutex
	inst    map[*kernel.Kernel]engine.Instance
	pending map[*kernel.Kernel]pendingCall // the call whose answer (or error text) the kernel's next take copies
	calls   []brcCall
	frame   []byte
	reached chan struct{}
	release chan struct{}
}

// pendingCall: a call's index in calls, the length the kernel was told, and whether it is the signer's
// answer (else the error text).
type pendingCall struct {
	idx, n int
	ok     bool
}

func newSignSeen() *signSeen {
	return &signSeen{inst: map[*kernel.Kernel]engine.Instance{}, pending: map[*kernel.Kernel]pendingCall{}}
}

// backend: b with its runtime traced into s.
func (s *signSeen) backend(b enginetest.Backend) enginetest.Backend {
	return enginetest.Backend{Name: b.Name, New: func() engine.Runtime { return &signTrace{Runtime: b.New(), s: s} }}
}

func (s *signSeen) all() []brcCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]brcCall(nil), s.calls...)
}

func (s *signSeen) count() int { return len(s.all()) }

// of: the calls for the request whose request ID is rid.
func (s *signSeen) of(rid string) []brcCall {
	var out []brcCall
	for _, c := range s.all() {
		if c.in["request_id"] == rid {
			out = append(out, c)
		}
	}
	return out
}

// hold: the next `wallet` request carrying exactly frame waits until the returned release is
// called; reached is closed when it is waiting.
func (s *signSeen) hold(frame []byte) (reached <-chan struct{}, release func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frame, s.reached, s.release = frame, make(chan struct{}), make(chan struct{})
	rel := s.release
	var once sync.Once
	return s.reached, func() { once.Do(func() { close(rel) }) }
}

func (s *signSeen) mem(k *kernel.Kernel, p, n uint64) []byte {
	s.mu.Lock()
	i := s.inst[k]
	s.mu.Unlock()
	if i == nil {
		return nil
	}
	m := i.Memory()
	if p+n > uint64(len(m)) {
		return nil
	}
	return append([]byte(nil), m[p:p+n]...)
}

type signTrace struct {
	engine.Runtime
	s *signSeen
}

func (r *signTrace) Compile(b []byte) (engine.Module, error) {
	m, err := r.Runtime.Compile(b)
	if err != nil {
		return nil, err
	}
	return &signModule{Module: m, s: r.s}, nil
}

func (r *signTrace) Hosts(defs []engine.HostDef) (engine.Hosts, error) {
	out := append([]engine.HostDef(nil), defs...)
	for i, d := range out {
		if d.Module != "skein_peer" {
			continue
		}
		switch fn := d.Fn; d.Name {
		case "request":
			out[i].Fn = func(c engine.Caller, st []uint64) error {
				k, ok := c.Data().(*kernel.Kernel)
				if !ok {
					return fn(c, st)
				}
				op := string(r.s.mem(k, uint64(uint32(st[0])), uint64(uint32(st[1]))))
				v := r.s.mem(k, uint64(uint32(st[2])), uint64(uint32(st[3])))
				if op == "wallet" {
					r.s.gate(v)
				}
				err := fn(c, st)
				if op == "brc104.sign" && err == nil {
					// skein_peer.request answers the answer's length, or -(len+1) with the error text.
					in, _ := dagcbor.Map(v)
					n := int(int32(uint32(st[0])))
					hd := pendingCall{n: n, ok: n >= 0}
					if !hd.ok {
						hd.n = -n - 1
					}
					r.s.mu.Lock()
					r.s.calls = append(r.s.calls, brcCall{in: in})
					hd.idx = len(r.s.calls) - 1
					r.s.pending[k] = hd
					r.s.mu.Unlock()
				}
				return err
			}
		case "take":
			out[i].Fn = func(c engine.Caller, st []uint64) error {
				err := fn(c, st)
				k, ok := c.Data().(*kernel.Kernel)
				if !ok || err != nil {
					return err
				}
				r.s.mu.Lock()
				hd, has := r.s.pending[k]
				delete(r.s.pending, k)
				r.s.mu.Unlock()
				if !has {
					return nil
				}
				// The kernel took what it was told the length of: read it back from where it put it.
				b := r.s.mem(k, uint64(uint32(st[0])), uint64(hd.n))
				r.s.mu.Lock()
				if hd.ok {
					r.s.calls[hd.idx].out, _ = dagcbor.Map(b)
				} else {
					r.s.calls[hd.idx].why = string(b)
				}
				r.s.mu.Unlock()
				return nil
			}
		}
	}
	return r.Runtime.Hosts(out)
}

// gate: the wallet request v (a dag-cbor byte string, the frame) waits when it is the held frame.
func (s *signSeen) gate(v []byte) {
	x, err := dagcbor.Decode(v)
	f, _ := x.([]byte)
	s.mu.Lock()
	if err != nil || s.frame == nil || !bytes.Equal(f, s.frame) {
		s.mu.Unlock()
		return
	}
	s.frame = nil
	reached, release := s.reached, s.release
	s.mu.Unlock()
	close(reached)
	<-release
}

type signModule struct {
	engine.Module
	s *signSeen
}

func (m *signModule) Instantiate(h engine.Hosts, data any) (engine.Instance, error) {
	i, err := m.Module.Instantiate(h, data)
	if err != nil {
		return nil, err
	}
	if k, ok := data.(*kernel.Kernel); ok {
		m.s.mu.Lock()
		m.s.inst[k] = i
		m.s.mu.Unlock()
	}
	return i, nil
}

// ------------------------------------------------------------------ the client's wire

// exchange: one request go-sdk's client sent (its headers) and the answer as it came over the wire
// (go-sdk's client does not hand the BRC-104 reply headers on, nor an answer it refuses).
type exchange struct {
	path   string
	req    http.Header
	status int
	resp   http.Header
	body   []byte
}

// tap: an http.RoundTripper that dials the host and keeps every exchange but the handshake.
type tap struct {
	mu   sync.Mutex
	got  []exchange
	base http.RoundTripper
}

func (p *tap) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/.well-known/auth") {
		return p.base.RoundTrip(r)
	}
	// Kept as sent (an answer not come yet: status 0), then with its answer.
	p.mu.Lock()
	p.got = append(p.got, exchange{path: r.URL.Path, req: r.Header.Clone()})
	at := len(p.got) - 1
	p.mu.Unlock()
	resp, err := p.base.RoundTrip(r)
	if err != nil {
		return resp, err
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	p.mu.Lock()
	p.got[at].status, p.got[at].resp, p.got[at].body = resp.StatusCode, resp.Header.Clone(), b
	p.mu.Unlock()
	return resp, nil
}

// last: the latest exchange on path, and how many were sent to it.
func (p *tap) last(t testing.TB, path string) (exchange, int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	n, at := 0, -1
	for i, x := range p.got {
		if x.path == path {
			n, at = n+1, i
		}
	}
	if at < 0 {
		t.Fatalf("nothing was sent to %s", path)
	}
	return p.got[at], n
}

// tapClient: go-sdk's own BRC-104 client (authhttp.AuthFetch) with a fresh key, its wire tapped.
func (v *env) tapClient() (*client, *tap) {
	k, _ := ec.NewPrivateKey()
	w, _ := wallet.NewCompletedProtoWallet(k)
	p := &tap{base: dialer(v.h.Addr().String())}
	return &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(p), authhttp.WithoutLogging())}, p
}

// ------------------------------------------------------------------ the instance and its threads

// brcRows: the test program's read, /ping (ends in its first handler step), /launch (launches a
// child thread and waits on it: ends in a LATER step, `resumed`) and /fieldsrun-sign (waits on the
// signing thread its first step starts: ends in `next`) — any sender, the check `pass`.
var brcRows = []any{
	map[string]any{"kind": "read", "path": "/read", "role": "anyone", "handler": "next.main.read"},
	map[string]any{"kind": "request", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "path": "/launch", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.launch"},
	map[string]any{"kind": "request", "path": "/fieldsrun-sign", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.fieldsrun"},
}

// onStore: fn on a view of h's set read straight from the store (a stopped instance too: the pool
// opens no view of one).
func (v *env) onStore(h string, fn func(s store.View) error) {
	v.t.Helper()
	s, err := v.h.Store().View(h)
	if err != nil {
		v.t.Fatal(err)
	}
	defer s.Close()
	if err := fn(s); err != nil {
		v.t.Fatal(err)
	}
}

// threadOfRequest: the thread of h admitted for the brc104 request whose request ID is rid (its
// admitting step, `kernel.commit`, links the request record).
func (v *env) threadOfRequest(h, rid string) cid.Cid {
	v.t.Helper()
	var th cid.Cid
	v.onStore(h, func(s store.View) error {
		rows := versionsOf(v.t, s, store.StepFact)
		for i := len(rows) - 1; i >= 0; i-- {
			st, err := store.ReadStep(s, rows[i].Record)
			if err != nil {
				return err
			}
			kp := getMap(v.t, s, st.Kernel)
			rc, ok := kp["request"].(cid.Cid)
			if kp["method"] != "kernel.commit" || !ok {
				continue
			}
			if sig, _ := getMap(v.t, s, rc)["signature"].(map[string]any); sig["requestId"] == rid {
				th = st.Thread
				return nil
			}
		}
		return nil
	})
	if !th.Defined() {
		v.t.Fatalf("no thread of %s was admitted for the request %s", h, rid)
	}
	return th
}

// ending: thread th of h as its newest step left it — whether it ended, its `client` (decoded; nil:
// none) and how many steps it has (place 0 of kernel/thread/<th>).
func (v *env) ending(h string, th cid.Cid) (ended bool, client map[string]any, steps int) {
	v.t.Helper()
	v.onStore(h, func(s store.View) error {
		st, ok, err := store.ThreadStep(s, th)
		if err != nil || !ok {
			return err
		}
		ended = st.Ended
		if st.Client.Defined() {
			client = getMap(v.t, s, st.Client)
		}
		for _, f := range versionsOf(v.t, s, "kernel/thread/"+th.String()) {
			if f.I == 0 {
				steps++
			}
		}
		return nil
	})
	return
}

// sameAsPart: the answer's six x-bsv-auth-* headers are the signer's answer (the part's version,
// identity key, nonce, signature), the request's ID, and the client's initialNonce.
func sameAsPart(t testing.TB, what string, x exchange, part map[string]any) {
	t.Helper()
	h := x.resp
	sig, _ := part["signature"].([]byte)
	id, _ := part["identityKey"].([]byte)
	if len(sig) == 0 || h.Get("x-bsv-auth-signature") != hex.EncodeToString(sig) || h.Get("x-bsv-auth-nonce") != part["nonce"] ||
		h.Get("x-bsv-auth-identity-key") != hex.EncodeToString(id) || h.Get("x-bsv-auth-version") != part["version"] ||
		h.Get("x-bsv-auth-request-id") != x.req.Get("x-bsv-auth-request-id") {
		t.Fatalf("%s: the answer's headers %v, the part %v", what, h, part)
	}
}

// 7.1 and 7.3-1 (both backends): go-sdk's own client verifies answers signed through the kernel's
// call, for a read (the kernel's `{response}`), a request ending in its FIRST handler step (/ping)
// and one ending in a LATER step (/launch: it waits on a launched thread and answers from its
// `resumed` step). Each answer made exactly one `brc104.sign` call, handed the request's session
// (its x-bsv-auth-your-nonce), the client's key, the request ID and the answer's status; each
// answer's x-bsv-auth-signature (and nonce, identity key, version) is the signer's answer to that
// call — for a request, the part stored on its ending step's `client`, the very bytes the client
// got. (D-7, a handler's own headers, is not here: no test program answers with headers.)
func TestBRC104SignedByTheKernelsCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{answerWait: 20 * time.Second})
		v.signAppWith("sk", brcRows, nil)
		c, wire := v.tapClient()
		for _, x := range []struct {
			method, path string
			steps        int // the ending step's place in its thread (0: a read, no thread)
			want         func(m map[string]any) bool
		}{
			{"GET", "/read", 0, func(m map[string]any) bool { return m["read"] == "/read" }},
			{"POST", "/ping", 2, func(m map[string]any) bool { return m["path"] == "/ping" }},
			{"POST", "/launch", 3, func(m map[string]any) bool { r, _ := m["resolved"].([]byte); return string(r) == "child" }},
		} {
			before := seen.count()
			var r reply
			if x.method == "GET" {
				r = c.fetch(t, "GET", v.at("sk", x.path), "", nil)
			} else {
				r = c.fetch(t, "POST", v.at("sk", x.path), "application/octet-stream", []byte(x.path))
			}
			if m, err := dagcbor.Map(r.body); r.status != 200 || err != nil || !x.want(m) {
				t.Fatalf("%s: %s %v", x.path, r, m)
			}
			ex, _ := wire.last(t, x.path)
			rid := ex.req.Get("x-bsv-auth-request-id")
			calls := seen.all()[before:]
			if len(calls) != 1 || calls[0].out == nil {
				t.Fatalf("%s: %d brc104.sign calls for one answer: %+v", x.path, len(calls), calls)
			}
			in := calls[0].in
			if in["request_id"] != rid || in["session"] != ex.req.Get("x-bsv-auth-your-nonce") || in["status"] != int64(200) ||
				!bytes.Equal(in["peer"].([]byte), c.key.PubKey().Compressed()) {
				t.Fatalf("%s: what the kernel handed the signer: %v", x.path, in)
			}
			sameAsPart(t, x.path, ex, calls[0].out)
			if x.steps == 0 {
				continue
			}
			th := v.threadOfRequest("sk", rid)
			ended, cl, steps := v.ending("sk", th)
			if !ended || steps != x.steps || cl == nil {
				t.Fatalf("%s: ended %v after %d steps (want %d), client %v", x.path, ended, steps, x.steps, cl)
			}
			part, _ := cl["signature"].(map[string]any)
			if part["scheme"] != "brc104" || part["requestId"] != rid || part["nonce"] != calls[0].out["nonce"] {
				t.Fatalf("%s: the stored part %v, the signer's answer %v", x.path, part, calls[0].out)
			}
			sameAsPart(t, x.path+" (stored)", ex, part)
		}
	})
}

// 7.3-6 THE SESSION IS GONE (C-2 (a)), both backends. (1) A request on /fieldsrun-sign waits on the
// signing thread its first step started; that thread's one step is held at its wallet call (the
// request's thread waits on a launched thread); the host's sessions are cleared; the step is let
// go: the request's thread ends in `next`, its ending step lands with its answer (200 {n: 2, note})
// and NO signature part — the one brc104.sign call it made failed, "no live session" — and the
// waiting client gets 500 ERR_HOST, unsigned, sent once. (2) Restart: another such request, its
// signing step held; the instance stopped (StopInstance: the call running finishes, nothing more
// runs on it); the step let go and landed; the host stopped and started again (the sessions gone
// with the process): the due service runs the request's thread's `next` step — its one call fails,
// "no live session" — and the step lands, ending the thread with its answer and no part; nothing
// refused.
func TestBRC104SessionGone(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{answerWait: 20 * time.Second})
		v.signAppWith("sk", brcRows, nil)
		var c *client
		var wire *tap
		send := func(frame []byte) (<-chan error, func()) {
			t.Helper()
			reached, release := seen.hold(frame)
			done := make(chan error, 1)
			go func() {
				_, err := c.af.Fetch(context.Background(), v.at("sk", "/fieldsrun-sign"),
					&authhttp.SimplifiedFetchRequestOptions{Method: "POST", Body: frame, Headers: map[string]string{"content-type": "application/octet-stream"}})
				done <- err
			}()
			select {
			case err := <-done:
				release()
				t.Fatalf("answered before the signing step asked the wallet: %v", err)
			case <-reached:
			case <-time.After(20 * time.Second):
				release()
				t.Fatal("the signing step never asked the wallet")
			}
			return done, release
		}
		landed := func(what string, frame []byte, rid string) {
			t.Helper()
			th := v.threadOfRequest("sk", rid)
			until(t, what+": the request's thread ends", func() bool { e, _, _ := v.ending("sk", th); return e })
			_, cl, steps := v.ending("sk", th)
			body, _ := cl["body"].([]byte)
			m, err := dagcbor.Map(body)
			if cl["status"] != int64(200) || err != nil || m["n"] != int64(2) || !bytes.Equal(m["note"].([]byte), frame) || steps != 3 {
				t.Fatalf("%s: the ending step's client %v (%v), %d steps", what, cl, m, steps)
			}
			if _, has := cl["signature"]; has {
				t.Fatalf("%s: the client carries a signature part: %v", what, cl["signature"])
			}
			calls := seen.of(rid)
			if len(calls) != 1 || calls[0].out != nil || !strings.Contains(calls[0].why, "no live session") {
				t.Fatalf("%s: the brc104.sign calls: %+v", what, calls)
			}
		}

		// (1) Cleared while the request's thread waits on its signing thread.
		c, wire = v.tapClient()
		frame := sigFrame([]byte("gone"))
		done, release := send(frame)
		v.h.Sessions().Clear()
		release()
		if err := <-done; err == nil {
			t.Fatal("go-sdk's client accepted an unsigned answer")
		}
		ex, n := wire.last(t, "/fieldsrun-sign")
		if n != 1 || ex.status != 500 || signedReply(reply{ex.status, ex.resp, ex.body}) {
			t.Fatalf("the waiting client: %d sends, %d %v %s", n, ex.status, ex.resp, ex.body)
		}
		wantErr(t, reply{ex.status, ex.resp, ex.body}, 500, "ERR_HOST")
		landed("cleared", frame, ex.req.Get("x-bsv-auth-request-id"))

		// (2) A restart while the request's thread waits (a new client: the first's session is gone).
		c, wire = v.tapClient()
		frame = sigFrame([]byte("restart"))
		done, release = send(frame)
		if err := v.h.StopInstance(context.Background(), "sk"); err != nil {
			release()
			t.Fatal(err)
		}
		release()
		ex, _ = wire.last(t, "/fieldsrun-sign")
		rid := ex.req.Get("x-bsv-auth-request-id")
		th := v.threadOfRequest("sk", rid)
		if e, _, _ := v.ending("sk", th); e {
			t.Fatal("the request's thread ended on a stopped instance")
		}
		v.stop()
		<-done
		if len(seen.of(rid)) != 0 {
			t.Fatalf("a brc104.sign call before the restart: %+v", seen.of(rid))
		}
		v.start()
		landed("restarted", frame, rid)
	})
}

// 7.3-7 A HOST ANSWER IS SIGNED BY THE FRONT (C-1 (a)), both backends: a brc104 request whose thread
// outlives AnswerWait (it waits on a thread that is never due: stillApp) gets the front's 202
// accepted, signed by the front through the module on the request's session — go-sdk's client
// accepts it — and the kernel made no brc104.sign call.
func TestBRC104AcceptedSignedByTheFront(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{answerWait: 300 * time.Millisecond})
		still := v.stillApp("sg")
		c, wire := v.tapClient()
		before := seen.count()
		r := c.fetch(t, "POST", v.at("sg", "/awaitthread"), "application/octet-stream", still)
		if r.status != 202 || !has(r.body, `"status":"accepted"`) {
			t.Fatalf("%s", r)
		}
		ex, _ := wire.last(t, "/awaitthread")
		if !signedReply(reply{ex.status, ex.resp, ex.body}) || ex.resp.Get("x-bsv-auth-request-id") != ex.req.Get("x-bsv-auth-request-id") {
			t.Fatalf("the 202's headers: %v", ex.resp)
		}
		if n := seen.count() - before; n != 0 {
			t.Fatalf("%d brc104.sign calls for the front's own answer", n)
		}
	})
}
