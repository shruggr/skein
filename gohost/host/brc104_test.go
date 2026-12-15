package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/auth/authpayload"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/util"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-sdk/wallet/substrates"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/kernel"
	"github.com/shruggr/skein/gohost/store"
)

// plan-ka-brc104 (7.1, 7.3 items 1, 6, 7) and the session door (7.3-1, 7.3-11): a brc104 request's
// answer is signed by the kernel's call `brc104.sign` to the host's signer (auth.Signer); the
// handshake is the instance's `kernel.session` step. The host builds its pool
// itself (no hook on pool.Config.BRC104), so these tests see the call where the host lets a test
// in: the engine runtime (Config.Runtime). signTrace wraps the kernel's import skein_peer.request
// and skein_peer.take: each `brc104.sign` call is kept with what the kernel handed the signer and
// what the signer answered (or the error text the kernel got). Test only.

// brcCall: one `brc104.sign` call: the kernel's {peer, peer_nonce, request_id, status, headers, body},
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
	sigs    int      // the kernel's wallet frames asking createSignature (call 15)
	made    [][]byte // every signature a wallet answer handed any module (the kernel, the BRC-104 module)
	keys    int      // the getPublicKey frames (call 8) answered
	frame   []byte
	reached chan struct{}
	release chan struct{}
}

// pendingCall: a call's index in calls, the length the kernel was told, and whether it is the signer's
// answer (else the error text); wallet: a wallet request's frame instead (its answer kept by
// walletAnswer).
type pendingCall struct {
	idx, n int
	ok     bool
	wallet []byte
}

// walletAnswer: a wallet request (v: the dag-cbor byte string of its frame) and its answer: a
// createSignature's signature kept, a getPublicKey counted.
func (s *signSeen) walletAnswer(v, ans []byte) {
	x, err := dagcbor.Decode(v)
	f, _ := x.([]byte)
	if err != nil || len(f) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	switch f[0] {
	case 8:
		s.keys++
	case 15:
		if sig := madeSignature(ans); sig != nil {
			s.made = append(s.made, sig)
		}
	}
}

// walletSignatures: the signatures wallet answers handed any module, and how many getPublicKey frames
// were answered.
func (s *signSeen) walletSignatures() ([][]byte, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]byte(nil), s.made...), s.keys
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

// signatures: how many createSignature frames the kernel sent its wallet.
func (s *signSeen) signatures() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sigs
}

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
					// Another module's (the BRC-104 module's): its wallet answer is held in its PeerState.
					p, isPeer := c.Data().(engine.Peered)
					if !isPeer {
						return fn(c, st)
					}
					mem := p.Peer().Inst.Memory()
					op, _ := engine.Span(mem, uint32(st[0]), uint32(st[1]))
					v, _ := engine.Span(mem, uint32(st[2]), uint32(st[3]))
					op, v = append([]byte(nil), op...), append([]byte(nil), v...)
					err := fn(c, st)
					if err == nil && string(op) == "wallet" && int32(uint32(st[0])) >= 0 {
						r.s.walletAnswer(v, p.Peer().Held)
					}
					return err
				}
				op := string(r.s.mem(k, uint64(uint32(st[0])), uint64(uint32(st[1]))))
				v := r.s.mem(k, uint64(uint32(st[2])), uint64(uint32(st[3])))
				if op == "wallet" {
					if x, err := dagcbor.Decode(v); err == nil {
						if f, _ := x.([]byte); len(f) > 0 && f[0] == 15 {
							r.s.mu.Lock()
							r.s.sigs++
							r.s.mu.Unlock()
						}
					}
					r.s.gate(v)
				}
				err := fn(c, st)
				if op == "wallet" && err == nil {
					if n := int(int32(uint32(st[0]))); n >= 0 {
						r.s.mu.Lock()
						r.s.pending[k] = pendingCall{n: n, ok: true, wallet: v}
						r.s.mu.Unlock()
					}
				}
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
				if hd.wallet != nil {
					r.s.walletAnswer(hd.wallet, b)
					return nil
				}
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
	return newClient(k, w, p), p
}

// ------------------------------------------------------------------ the instance and its threads

// brcRows: the test program's read, /ping (ends in its first handler step), /launch (launches a
// child thread and waits on it: ends in a LATER step, `resumed`) and /fieldsrun-sign (waits on the
// signing thread its first step starts: ends in `next`) — any sender, the check `pass`.
var brcRows = []any{
	map[string]any{"kind": "read", "path": "/read", "role": "anyone", "handler": "next.main.read"},
	map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
	map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/launch", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.launch"},
	map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/fieldsrun-sign", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.fieldsrun"},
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
// admitting step, `kernel.commit`, links the request record as its arrival).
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
			rc, ok := st.Arrival["request"].(cid.Cid)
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

// sameAsPart: the answer's six x-bsv-auth-* headers are the part's (version, identity key, nonce,
// your-nonce, signature) and the request's ID.
func sameAsPart(t testing.TB, what string, x exchange, part map[string]any) {
	t.Helper()
	h := x.resp
	sig, _ := part["signature"].([]byte)
	id, _ := part["identityKey"].([]byte)
	your, _ := part["yourNonce"].(string)
	if len(sig) == 0 || h.Get("x-bsv-auth-signature") != hex.EncodeToString(sig) || h.Get("x-bsv-auth-nonce") != part["nonce"] ||
		h.Get("x-bsv-auth-identity-key") != hex.EncodeToString(id) || h.Get("x-bsv-auth-version") != part["version"] ||
		your == "" || h.Get("x-bsv-auth-your-nonce") != your || h.Get("x-bsv-auth-request-id") != x.req.Get("x-bsv-auth-request-id") {
		t.Fatalf("%s: the answer's headers %v, the part %v", what, h, part)
	}
}

// 7.1, 7.3-1 and 7.3-8 (both backends): go-sdk's own client verifies answers signed through the
// kernel's call for a request ending in its FIRST handler step (/ping) and one ending in a LATER step
// (/launch: it waits on a launched thread and answers from its `resumed` step). Each answer made
// exactly one `brc104.sign` call, handed the client's key, the client's initialNonce (the session
// fact's peer_nonce: the answer's x-bsv-auth-your-nonce), the request ID and the answer's status;
// each answer's six headers are the part stored on its ending step's `client`, the very bytes the
// client got. A READ row's answer to the same client is plain (no call, no x-bsv-auth-* header) and
// go-sdk's client refuses it. (D-7, a handler's own headers, is not here: no test program answers
// with headers.)
func TestBRC104SignedByTheKernelsCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{answerWait: 20 * time.Second})
		v.signAppWith("sk", brcRows, nil)
		c, wire := v.tapClient()
		for _, x := range []struct {
			path  string
			steps int // the ending step's place in its thread
			want  func(m map[string]any) bool
		}{
			{"/ping", 2, func(m map[string]any) bool { return m["path"] == "/ping" }},
			{"/launch", 3, func(m map[string]any) bool { r, _ := m["resolved"].([]byte); return string(r) == "child" }},
		} {
			before := seen.count()
			r := c.fetch(t, "POST", v.at("sk", x.path), "application/octet-stream", []byte(x.path))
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
			if len(in) != 6 || in["request_id"] != rid || in["peer_nonce"] != ex.resp.Get("x-bsv-auth-your-nonce") || in["status"] != int64(200) ||
				!bytes.Equal(in["peer"].([]byte), c.key.PubKey().Compressed()) {
				t.Fatalf("%s: what the kernel handed the signer: %v", x.path, in)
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
			v.recheckPart(t, "sk", cl, c.key.PubKey())
		}
		// A read row: its answer as the read stated it, plain; go-sdk's client refuses it.
		before := seen.count()
		_, err := c.af.Fetch(context.Background(), v.at("sk", "/read"), &authhttp.SimplifiedFetchRequestOptions{Method: "GET"})
		if err == nil || !strings.Contains(err.Error(), "failed to authenticate") {
			t.Fatalf("a read row's plain answer to go-sdk's client: %v", err)
		}
		ex, _ := wire.last(t, "/read")
		if m, _ := dagcbor.Map(ex.body); ex.status != 200 || m["read"] != "/read" {
			t.Fatalf("the read's answer on the wire: %d %v", ex.status, m)
		}
		for k := range ex.resp {
			if strings.HasPrefix(strings.ToLower(k), "x-bsv-auth") {
				t.Fatalf("a read's answer carries %s", k)
			}
		}
		if n := seen.count() - before; n != 0 {
			t.Fatalf("a read made %d brc104.sign calls", n)
		}
	})
}

// keyWire: the instance h's wallet as go-sdk's wire client (each frame answered by Keys.Answer).
type keyWire struct {
	v *env
	h string
}

func (k keyWire) TransmitToWallet(ctx context.Context, m []byte) ([]byte, error) {
	return k.v.h.Keys().Answer(ctx, k.h, m)
}

// derivedForSelf: the instance h's own child key toward peer under [2, "auth message signature"] and
// keyID — one getPublicKey (forSelf) by its wallet: what a stored signature of h's re-checks against.
func (v *env) derivedForSelf(t testing.TB, h, keyID string, peer *ec.PublicKey) *ec.PublicKey {
	t.Helper()
	w := &substrates.WalletWireTransceiver{Wire: keyWire{v, h}}
	r, err := w.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{ForSelf: util.BoolPtr(true), EncryptionArgs: wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "auth message signature"},
		KeyID:      keyID, Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: peer}}}, "")
	if err != nil {
		t.Fatal(err)
	}
	return r.PublicKey
}

// verifiesAs: der is a signature by pub over data (sha256, as go-sdk's ProtoWallet signs).
func verifiesAs(t testing.TB, what string, der, data []byte, pub *ec.PublicKey) {
	t.Helper()
	sig, err := ec.ParseSignature(der)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if h := sha256.Sum256(data); !sig.Verify(h[:], pub) {
		t.Fatalf("%s: the stored signature does not verify", what)
	}
}

// 7.3-11 (a handled answer): a stored `client.signature` part re-checks from the store alone plus one
// derivation by the instance: the response payload rebuilt from the stored client (request ID,
// status, headers, body), key ID "<nonce> <yourNonce>", the client's key.
func (v *env) recheckPart(t testing.TB, h string, cl map[string]any, peer *ec.PublicKey) {
	t.Helper()
	part, _ := cl["signature"].(map[string]any)
	rid, err := base64.StdEncoding.DecodeString(part["requestId"].(string))
	if err != nil {
		t.Fatal(err)
	}
	hd := http.Header{}
	if hs, ok := cl["headers"].(map[string]any); ok {
		for k, x := range hs {
			hd.Set(k, x.(string))
		}
	}
	st, _ := cl["status"].(int64)
	body, _ := cl["body"].([]byte)
	payload, err := authpayload.FromResponse(rid, authpayload.SimplifiedHttpResponse{StatusCode: int(st), Header: hd, Body: body})
	if err != nil {
		t.Fatal(err)
	}
	kid := part["nonce"].(string) + " " + part["yourNonce"].(string)
	verifiesAs(t, "the stored part", part["signature"].([]byte), payload, v.derivedForSelf(t, h, kid, peer))
}

// 7.3-1, 7.3-11 THE HANDSHAKE IS A STEP (through the host): POST /.well-known/auth is admitted and its
// thread's one `kernel.session` step answers the initialResponse, plain (no x-bsv-auth-* header);
// its signature verifies with go-sdk's own VerifySignature (key ID "<theirs> <ours>", counterparty the
// instance); ours is base64(SHA-384(the stored request record's bytes)), 48 bytes; the instance
// states kernel/session/<hex of ours> {nonce, peer, peer_nonce}; and the stored answer re-checks from
// the store alone plus one forSelf derivation by the instance's wallet.
func TestHandshakeIsAStep(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		k, _ := ec.NewPrivateKey()
		theirs := make([]byte, 32)
		rand.Read(theirs)
		body, _ := json.Marshal(map[string]any{"version": "0.1", "messageType": "initialRequest", "identityKey": k.PubKey().ToDERHex(),
			"initialNonce": base64.StdEncoding.EncodeToString(theirs), "requestedCertificates": map[string]any{"certifiers": []any{}, "types": map[string]any{}}})
		r := v.post("/@appa/.well-known/auth", body)
		if r.status != 200 || r.header.Get("Content-Type") != "application/json" {
			t.Fatalf("the handshake: %s", r)
		}
		for h := range r.header {
			if strings.HasPrefix(strings.ToLower(h), "x-bsv-auth") {
				t.Fatalf("the handshake's answer carries %s", h)
			}
		}
		var resp struct {
			MessageType, IdentityKey, InitialNonce, YourNonce string
			Signature                                         []int
		}
		if err := json.Unmarshal(r.body, &resp); err != nil || resp.MessageType != "initialResponse" || resp.YourNonce != base64.StdEncoding.EncodeToString(theirs) {
			t.Fatalf("the initialResponse: %s %v", r.body, err)
		}
		if resp.IdentityKey != hex.EncodeToString(v.identity("appa")) {
			t.Fatalf("the identity %s, the instance's %x", resp.IdentityKey, v.identity("appa"))
		}
		der := make([]byte, len(resp.Signature))
		for i, x := range resp.Signature {
			der[i] = byte(x)
		}
		ours, err := base64.StdEncoding.DecodeString(resp.InitialNonce)
		if err != nil || len(ours) != 48 {
			t.Fatalf("ours %q: %v", resp.InitialNonce, err)
		}
		srv, _ := ec.PublicKeyFromString(resp.IdentityKey)
		cw, _ := wallet.NewCompletedProtoWallet(k)
		kid := base64.StdEncoding.EncodeToString(theirs) + " " + resp.InitialNonce
		sig, err := ec.ParseSignature(der)
		if err != nil {
			t.Fatal(err)
		}
		data := append(append([]byte{}, theirs...), ours...)
		vr, err := cw.VerifySignature(context.Background(), wallet.VerifySignatureArgs{EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: "auth message signature"},
			KeyID:      kid, Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: srv}}, Data: data, Signature: sig}, "")
		if err != nil || !vr.Valid {
			t.Fatalf("go-sdk's VerifySignature: %v %v", vr, err)
		}

		// The thread: its admitting step and ONE kernel.session step; ours is SHA-384 of the record's
		// bytes; the session fact; the stored answer the bytes the client got.
		var th cid.Cid
		var sess map[string]any
		v.onStore("appa", func(s store.View) error {
			rows := versionsOf(t, s, store.StepFact)
			for i := len(rows) - 1; i >= 0; i-- {
				st, err := store.ReadStep(s, rows[i].Record)
				if err != nil {
					return err
				}
				kp := getMap(t, s, st.Kernel)
				rc, ok := st.Arrival["request"].(cid.Cid)
				if kp["method"] != "kernel.commit" || !ok {
					continue
				}
				raw, found, err := s.Get(rc.Bytes())
				if err != nil || !found {
					t.Fatalf("the record: %v %v", found, err)
				}
				if sum := sha512.Sum384(raw); bytes.Equal(sum[:], ours) {
					th = st.Thread
					break
				}
			}
			f := versionsOf(t, s, "kernel/session/"+hex.EncodeToString(ours))
			if len(f) != 1 {
				t.Fatalf("%d session facts", len(f))
			}
			sess = getMap(t, s, f[0].Record)
			return nil
		})
		if !th.Defined() {
			t.Fatal("no admitted record hashes to ours")
		}
		ended, cl, steps := v.ending("appa", th)
		if !ended || steps != 2 || !bytes.Equal(cl["body"].([]byte), r.body) || cl["signature"] != nil {
			t.Fatalf("the thread: ended %v, %d steps, client %v", ended, steps, cl)
		}
		if len(sess) != 3 || sess["nonce"] != resp.InitialNonce || sess["peer_nonce"] != resp.YourNonce || !bytes.Equal(sess["peer"].([]byte), k.PubKey().Compressed()) {
			t.Fatalf("the session fact %v", sess)
		}
		// 7.3-11: from the store alone (the session fact, the stored answer) plus one derivation.
		peer, err := ec.PublicKeyFromBytes(sess["peer"].([]byte))
		if err != nil {
			t.Fatal(err)
		}
		var stored struct{ Signature []int }
		json.Unmarshal(cl["body"].([]byte), &stored)
		sd := make([]byte, len(stored.Signature))
		for i, x := range stored.Signature {
			sd[i] = byte(x)
		}
		pn, _ := base64.StdEncoding.DecodeString(sess["peer_nonce"].(string))
		on, _ := base64.StdEncoding.DecodeString(sess["nonce"].(string))
		verifiesAs(t, "the stored initialResponse", sd, append(pn, on...), v.derivedForSelf(t, "appa", sess["peer_nonce"].(string)+" "+sess["nonce"].(string), peer))
	})
}

// 7.3-7 EVERY REFUSAL UNSIGNED (through the host, go-sdk's own client): no session, a bad signature,
// malformed headers, a role, no row, a check's refusal, a check's own answer (200, its type, header and
// body, written as the check gave them), a replay, a kernel operation's refusal — each a plain answer
// (no x-bsv-auth-* header), nothing written; neither the signer nor the wallet was asked for a
// signature by any of them.
func TestBRC104RefusalsPlain(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		seen := newSignSeen()
		v := newEnv(t, seen.backend(b), opt{answerWait: 20 * time.Second})
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		v.signAppWith("sk", []any{
			map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/ping", "role": "anyone", "checks": []any{"next.main.pass"}, "handler": "next.main.handle"},
			map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/admin", "role": "next.admin", "handler": "next.main.handle"},
			map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/refused", "role": "anyone", "checks": []any{"next.main.pass", "next.main.reject"}, "handler": "next.main.handle"},
			map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/answers", "role": "anyone", "checks": []any{"next.main.pass", "next.main.answers"}, "handler": "next.main.handle"},
			map[string]any{"kind": "request", "door": "kernel.brc104", "path": "/kernel/route", "role": "root", "handler": "kernel.route"},
		}, map[string][]string{"root": {hex.EncodeToString(k.PubKey().Compressed())}})
		c := newClient(k, w, dialer(v.h.Addr().String()))
		if r := c.fetch(t, "POST", v.at("sk", "/ping"), "application/octet-stream", []byte("first")); r.status != 200 || !signedReply(r) {
			t.Fatalf("ping: %s", r)
		}
		calls, sigs, tip := seen.count(), seen.signatures(), v.tipOf("sk")
		plain := func(what string, r reply, status int) {
			t.Helper()
			if r.status != status {
				t.Fatalf("%s: %s (want %d)", what, r, status)
			}
			for h := range r.header {
				if strings.HasPrefix(strings.ToLower(h), "x-bsv-auth") {
					t.Fatalf("%s: the refusal carries %s", what, h)
				}
			}
		}
		plain("a role", c.fetch(t, "POST", v.at("sk", "/admin"), "application/octet-stream", []byte("a")), 403)
		plain("no row", c.fetch(t, "POST", v.at("sk", "/nowhere"), "application/octet-stream", []byte("n")), 404)
		plain("a check's refusal", c.fetch(t, "POST", v.at("sk", "/refused"), "application/octet-stream", []byte("r")), 418)
		own := c.fetch(t, "POST", v.at("sk", "/answers"), "application/octet-stream", []byte("o"))
		plain("a check's own answer", own, 200)
		if ct, xc := own.header.Get("Content-Type"), own.header.Get("X-Check"); ct != "application/json" || xc != "1" || string(own.body) != `{"outputs":[]}` {
			t.Fatalf("a check's own answer: content-type %q, x-check %q, body %s", ct, xc, own.body)
		}
		plain("a kernel operation's refusal", c.fetch(t, "POST", v.at("sk", "/kernel/route"), "application/cbor", dagcbor.MustEncode(map[string]any{"no": "row"})), 400)
		ping := c.cap.last(t, "/ping")
		plain("a replay", v.again(t, ping, nil), 409)
		plain("a bad signature", v.again(t, ping, func(h http.Header) {
			n := make([]byte, 32)
			rand.Read(n)
			h.Set("X-Bsv-Auth-Nonce", base64.StdEncoding.EncodeToString(n))
		}), 401)
		plain("no session", v.again(t, ping, func(h http.Header) {
			h.Set("X-Bsv-Auth-Your-Nonce", base64.StdEncoding.EncodeToString(make([]byte, 48)))
		}), 401)
		plain("malformed", v.again(t, ping, func(h http.Header) { h.Del("X-Bsv-Auth-Request-Id") }), 400)
		if n, m := seen.count()-calls, seen.signatures()-sigs; n != 0 || m != 0 {
			t.Fatalf("the refusals asked the signer %d times and the wallet for %d signatures", n, m)
		}
		if v.tipOf("sk") != tip {
			t.Fatal("a refusal wrote")
		}
	})
}
