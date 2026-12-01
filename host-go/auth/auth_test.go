package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"

	"github.com/shruggr/skein/host-go/cbor"
	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/internal/js"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/wallet"
)

// brc104.ts against Go (fixtures/auth-vectors.ts → testdata/auth), byte for byte.

func load(t *testing.T, name string, v any) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("../testdata/auth", name))
	if err != nil {
		t.Fatalf("%v (node --experimental-strip-types --no-warnings --import ./host-go/fixtures/pin-random.ts host-go/fixtures/auth-vectors.ts)", err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatal(err)
	}
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// stream is fixtures/pin-random.ts's stream: SHA-256(seed ‖ u64be(i)), consumed in order.
type stream struct {
	seed    []byte
	counter uint64
	pool    []byte
}

func newStream(seed string) io.Reader { return &stream{seed: []byte(seed)} }

func (s *stream) Read(p []byte) (int, error) {
	for len(s.pool) < len(p) {
		var c [8]byte
		binary.BigEndian.PutUint64(c[:], s.counter)
		s.counter++
		h := sha256.Sum256(append(append([]byte{}, s.seed...), c[:]...))
		s.pool = append(s.pool, h[:]...)
	}
	n := copy(p, s.pool)
	s.pool = s.pool[n:]
	return n, nil
}

type answerV struct {
	Status  int
	Headers map[string]string
	Body    string
}

func (a answerV) http(t *testing.T) door.HTTPAnswer {
	return door.HTTPAnswer{Status: a.Status, Headers: a.Headers, Body: unhex(t, a.Body)}
}

func sameAnswer(t *testing.T, what string, got door.HTTPAnswer, want answerV) {
	t.Helper()
	if got.Status != want.Status || !reflect.DeepEqual(got.Headers, want.Headers) || hex.EncodeToString(got.Body) != want.Body {
		t.Errorf("%s:\n Go   %d %v %s\n Node %d %v %s", what, got.Status, got.Headers, got.Body, want.Status, want.Headers, unhex(t, want.Body))
	}
}

func TestFraming(t *testing.T) {
	var v struct {
		Requests []struct {
			Method, Path, Query, Body, Payload string
			Headers                            map[string]string
		}
		Responses []struct {
			Status        int
			Headers       map[string]string
			Body, Payload string
		}
	}
	load(t, "framing.json", &v)
	rid := make([]byte, 32)
	for i := range rid {
		rid[i] = byte(i)
	}
	for i, r := range v.Requests {
		if got := hex.EncodeToString(RequestPayload(rid, r.Method, r.Path, r.Query, r.Headers, unhex(t, r.Body))); got != r.Payload {
			t.Errorf("request %d: payload differs", i)
		}
	}
	for i, r := range v.Responses {
		if got := hex.EncodeToString(ResponsePayload(rid, r.Status, r.Headers, unhex(t, r.Body))); got != r.Payload {
			t.Errorf("response %d: payload differs", i)
		}
	}
	t.Logf("%d request and %d response payloads byte-equal", len(v.Requests), len(v.Responses))
}

func TestHeaders(t *testing.T) {
	var cases []struct {
		Name, Problem, Signature string
		Headers                  map[string]string
		Parsed                   *struct{ Version, IdentityKey, Nonce, YourNonce, RequestId, Signature string }
	}
	load(t, "headers.json", &cases)
	for _, c := range cases {
		if !IsSigned(c.Headers) {
			t.Errorf("%s: not signed", c.Name)
		}
		got, problem := Parse(c.Headers)
		if problem != c.Problem {
			t.Errorf("%s: problem %q, Node %q", c.Name, problem, c.Problem)
			continue
		}
		if c.Parsed == nil {
			continue
		}
		want := Headers{c.Parsed.Version, c.Parsed.IdentityKey, c.Parsed.Nonce, c.Parsed.YourNonce, c.Parsed.RequestId, c.Parsed.Signature}
		if got != want {
			t.Errorf("%s: %+v, Node %+v", c.Name, got, want)
		}
		enc, err := cbor.Encode(Signature(got))
		if err != nil || hex.EncodeToString(cbor.OfDagCbor(enc)) == "" || hex.EncodeToString(enc) != c.Signature {
			t.Errorf("%s: signature record %x, Node %s (%v)", c.Name, enc, c.Signature, err)
		}
	}
	if IsSigned(map[string]string{"x-bsv-authz": "1", "content-type": "x"}) || !IsSigned(map[string]string{"X-BSV-AUTH-NONCE": "1"}) {
		t.Error("IsSigned")
	}
	t.Logf("%d header sets equal (problems' texts, gathered headers, signature records)", len(cases))
}

func wallets(t *testing.T, masterHex, oneHex string) map[string]*wallet.Wallet {
	m, err := ec.PrivateKeyFromHex(masterHex)
	if err != nil {
		t.Fatal(err)
	}
	o, err := ec.PrivateKeyFromHex(oneHex)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]*wallet.Wallet{"master": keys.Master(m).Wallet("a", nil), "onekey": keys.OneKey(o).Wallet("a", nil)}
}

func TestHandshake(t *testing.T) {
	var v struct {
		Master, One string
		Cases       []struct {
			Mode, Name, Seed, Body, Error, ServerNonce string
			Answer                                     *answerV
			Session                                    *struct{ Client, ClientNonce string }
			Size                                       int
		}
	}
	load(t, "handshake.json", &v)
	ws := wallets(t, v.Master, v.One)
	for _, c := range v.Cases {
		s := &Sessions{}
		got := Handshake(s, "a", ws[c.Mode], unhex(t, c.Body), newStream(c.Seed))
		what := c.Mode + " " + c.Name
		if c.Error != "" {
			// Node's handshake threw: the handler's 500 ERR_INTERNAL with the text
			want := door.JSON(500, door.Obj{{K: "status", V: "error"}, {K: "code", V: "ERR_INTERNAL"}, {K: "description", V: c.Error}})
			sameAnswer(t, what, got, answerV{want.Status, want.Headers, hex.EncodeToString(want.Body)})
		} else {
			sameAnswer(t, what, got, *c.Answer)
		}
		if s.Size("a") != c.Size {
			t.Errorf("%s: %d sessions, Node %d", what, s.Size("a"), c.Size)
		}
		if c.Session != nil {
			x, ok := s.Get("a", c.ServerNonce)
			if !ok || x.Client != c.Session.Client || x.ClientNonce != c.Session.ClientNonce {
				t.Errorf("%s: session %+v %v, Node %+v", what, x, ok, *c.Session)
			}
		}
	}
	t.Logf("%d handshakes byte-equal (answers, server nonces, signatures, sessions kept)", len(v.Cases))
}

func TestReply(t *testing.T) {
	var hv struct{ Master, One string }
	load(t, "handshake.json", &hv)
	ws := wallets(t, hv.Master, hv.One)
	var v struct {
		Replies []struct {
			Mode, Seed, RequestId, Error string
			Session                      struct{ Client, ClientNonce string }
			Answer                       answerV
			Signed                       *answerV
		}
		SessionGone answerV
	}
	load(t, "reply.json", &v)
	for i, c := range v.Replies {
		got := SignReply(ws[c.Mode], Session{c.Session.Client, c.Session.ClientNonce}, c.RequestId, c.Answer.http(t), newStream(c.Seed))
		if c.Error != "" {
			if got.Status != 500 || !bytes.Contains(got.Body, []byte(c.Error)) {
				t.Errorf("reply %d: %s, Node threw %s", i, got.Body, c.Error)
			}
			continue
		}
		sameAnswer(t, fmt.Sprintf("reply %d", i), got, *c.Signed)
	}
	sameAnswer(t, "sessionGone", SessionGone(), v.SessionGone)
	t.Logf("%d signed replies byte-equal (headers incl. x-bsv-auth-signature); sessionGone equal", len(v.Replies))
}

func TestSessions(t *testing.T) {
	var steps []map[string]any
	load(t, "sessions.json", &steps)
	sv := func(x Session, ok bool) any {
		if !ok {
			return nil
		}
		return map[string]any{"client": x.Client, "clientNonce": x.ClientNonce}
	}
	s := &Sessions{}
	for i := 0; i < 1030; i++ {
		s.Put("a", fmt.Sprintf("n%d", i), Session{fmt.Sprintf("c%d", i), fmt.Sprintf("k%d", i)})
	}
	got := []map[string]any{{"do": "put a n0..n1029", "size": float64(s.Size("a")), "n0": sv(s.Get("a", "n0")), "n5": sv(s.Get("a", "n5")), "n6": sv(s.Get("a", "n6")), "n1029": sv(s.Get("a", "n1029"))}}
	s.Put("a", "n6", Session{"again", "again"})
	s.Put("a", "new", Session{"new", "new"})
	got = append(got, map[string]any{"do": "put n6 again, put new", "size": float64(s.Size("a")), "n6": sv(s.Get("a", "n6")), "n7": sv(s.Get("a", "n7")), "new": sv(s.Get("a", "new"))})
	s.Put("b", "n0", Session{"b", "b"})
	s.Forget("a")
	got = append(got, map[string]any{"do": "put b n0, forget a", "sizeA": float64(s.Size("a")), "sizeB": float64(s.Size("b")), "b0": sv(s.Get("b", "n0")), "a6": sv(s.Get("a", "n6"))})
	if !reflect.DeepEqual(got, steps) {
		t.Errorf("sessions:\n Go   %v\n Node %v", got, steps)
	}
}

func TestBase64(t *testing.T) {
	var cases []struct{ In, Out string }
	load(t, "base64.json", &cases)
	for _, c := range cases {
		if got := hex.EncodeToString(js.Base64(c.In)); got != c.Out {
			t.Errorf("Buffer.from(%q, base64) = %s, Node %s", c.In, got, c.Out)
		}
	}
}
