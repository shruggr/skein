package host

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/ipfs/go-cid"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/store"
)

// sent: one request as the client sent it, to send again (a replay) or altered.
type sent struct {
	method, url string
	header      http.Header
	body        []byte
}

// capture: an http.RoundTripper that dials the host whatever the URL's host name (so
// `<handle>.localhost` needs no resolver) and keeps every request it carried, and the last answer to
// one that is not a handshake (as it came on the wire).
type capture struct {
	mu   sync.Mutex
	got  []sent
	ans  *reply
	base http.RoundTripper
}

func dialer(addr string) *http.Transport {
	return &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	}}
}

func (c *capture) RoundTrip(r *http.Request) (*http.Response, error) {
	var b []byte
	if r.Body != nil {
		b, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b))
	}
	c.mu.Lock()
	c.got = append(c.got, sent{r.Method, r.URL.String(), r.Header.Clone(), b})
	c.mu.Unlock()
	resp, err := c.base.RoundTrip(r)
	if err != nil || strings.HasSuffix(r.URL.Path, "/.well-known/auth") {
		return resp, err
	}
	rb, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(rb))
	c.mu.Lock()
	c.ans = &reply{resp.StatusCode, resp.Header.Clone(), rb}
	c.mu.Unlock()
	return resp, nil
}

func (c *capture) last(t testing.TB, path string) sent {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := len(c.got) - 1; i >= 0; i-- {
		if strings.HasSuffix(strings.SplitN(c.got[i].url, "?", 2)[0], path) {
			return c.got[i]
		}
	}
	t.Fatalf("no request to %s was sent", path)
	return sent{}
}

// client: go-sdk's own BRC-104 client (authhttp.AuthFetch) with a fresh key. fetch answers with the
// headers as they came on the wire, and a plain answer (every refusal, a read's) as it came: go-sdk's
// client takes none.
type client struct {
	key *ec.PrivateKey
	af  *authhttp.AuthFetch
	cap *capture
}

func (v *env) client() *client {
	k, _ := ec.NewPrivateKey()
	w, _ := wallet.NewCompletedProtoWallet(k)
	return newClient(k, w, dialer(v.h.Addr().String()))
}

// newClient: go-sdk's client for k (its wallet w) over rt.
func newClient(k *ec.PrivateKey, w wallet.Interface, rt http.RoundTripper) *client {
	c := &capture{base: rt}
	return &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(c), authhttp.WithoutLogging()), cap: c}
}

// at: the URL of path at an instance's own host name.
func (v *env) at(handle, path string) string {
	_, port, _ := net.SplitHostPort(v.h.Addr().String())
	return "http://" + handle + ".localhost:" + port + path
}

func (c *client) fetch(t testing.TB, method, url, ctype string, body []byte) reply {
	t.Helper()
	o := &authhttp.SimplifiedFetchRequestOptions{Method: method, Body: body}
	if ctype != "" {
		o.Headers = map[string]string{"content-type": ctype}
	}
	c.cap.mu.Lock()
	c.cap.ans = nil
	c.cap.mu.Unlock()
	resp, err := c.af.Fetch(context.Background(), url, o)
	if err != nil && strings.Contains(err.Error(), "failed to authenticate") {
		// A plain answer (a refusal, a read's): go-sdk's client refuses it; the answer as it came.
		c.cap.mu.Lock()
		defer c.cap.mu.Unlock()
		if c.cap.ans == nil || signedReply(*c.cap.ans) {
			t.Fatalf("%s %s: %v", method, url, err)
		}
		return *c.cap.ans
	}
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	hd := resp.Header
	c.cap.mu.Lock()
	if c.cap.ans != nil {
		hd = c.cap.ans.header // as it came on the wire: go-sdk does not hand the x-bsv-auth-* headers on
	}
	c.cap.mu.Unlock()
	return reply{resp.StatusCode, hd, b}
}

// again: s sent again by a plain client (no BRC-104 of its own), after alter.
func (v *env) again(t testing.TB, s sent, alter func(h http.Header)) reply {
	t.Helper()
	req, err := http.NewRequest(s.method, s.url, bytes.NewReader(s.body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = s.header.Clone()
	if alter != nil {
		alter(req.Header)
	}
	resp, err := (&http.Client{Transport: dialer(v.h.Addr().String())}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, b}
}

func signedReply(r reply) bool { return r.header.Get("x-bsv-auth-signature") != "" }

// tipAdmitted: h's newest admitting step's arrival and the door its kernel part links (kernel-app
// stage 4: the admitting step, `kernel.commit`, links the door it admitted by, a block of its own;
// its arrival the stored request record).
func (v *env) tipAdmitted(h string) (arr, d map[string]any) {
	v.t.Helper()
	if err := v.h.Pool().View(context.Background(), h, func(s store.View) error {
		rows := versionsOf(v.t, s, store.StepFact)
		for i := len(rows) - 1; i >= 0; i-- {
			st, err := store.ReadStep(s, rows[i].Record)
			if err != nil {
				return err
			}
			kp := getMap(v.t, s, st.Kernel)
			dc, ok := kp["door"].(cid.Cid)
			if kp["method"] != "kernel.commit" || !ok {
				continue
			}
			arr, d = st.Arrival, getMap(v.t, s, dc)
			return nil
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return arr, d
}

// tipDoor: the door of h's newest admitting step.
func (v *env) tipDoor(h string) map[string]any {
	_, d := v.tipAdmitted(h)
	return d
}

// otherS: a DER signature with its other S (n − s): it still verifies (go-sdk takes either).
func otherS(t testing.TB, derHex string) string {
	b, _ := hex.DecodeString(derHex)
	sig, err := ec.ParseSignature(b)
	if err != nil {
		t.Fatal(err)
	}
	s := new(big.Int).Sub(ec.S256().N, sig.S)
	enc := func(x *big.Int) []byte {
		v := x.Bytes()
		if v[0]&0x80 != 0 {
			v = append([]byte{0}, v...)
		}
		return append([]byte{2, byte(len(v))}, v...)
	}
	body := append(enc(sig.R), enc(s)...)
	return hex.EncodeToString(append([]byte{0x30, byte(len(body))}, body...))
}

// THE SESSION DOOR AND THE SIGNED REPLY, with go-sdk's own client at an instance's own host name. The
// handshake is the instance's row; a handled request's answer is signed (the kernel's call); every
// refusal — the front's 400 and the kernel's 401, 409 — and a read's answer are plain.
func TestSigned(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		v.app("appb", true)
		c := v.client()

		// A signed committed request: the client accepted the signed reply.
		if r := c.fetch(t, "POST", v.at("appa", "/ping"), "application/octet-stream", []byte("hi")); r.status != 200 || !has(r.body, "/ping") {
			t.Fatalf("ping: %s", r)
		}
		if hs := c.cap.last(t, "/.well-known/auth"); !strings.HasPrefix(hs.url, "http://appa.localhost:") {
			t.Fatalf("the handshake went to %s", hs.url)
		}
		e, d := v.tipAdmitted("appa")
		if d["scheme"] != "kernel.brc104" || !bytes.Equal(d["principal"].([]byte), c.key.PubKey().Compressed()) || d["unique"] == nil {
			t.Fatalf("door %v", d)
		}
		// The stored record's signature part is the one the brc104 door read from the headers; its path the path as sent, base 0.
		var rec map[string]any
		if err := v.h.Pool().View(context.Background(), "appa", func(s store.View) error {
			rec = getMap(t, s, e["request"].(cid.Cid))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if p := rec["payload"].(map[string]any)["path"]; p != "/ping" || rec["signature"].(map[string]any)["scheme"] != "brc104" || d["base"] != nil {
			t.Fatalf("record %v", rec)
		}
		// A signed read: the read's answer, plain — go-sdk's client refuses it.
		if _, err := c.af.Fetch(context.Background(), v.at("appa", "/read"), &authhttp.SimplifiedFetchRequestOptions{Method: "GET"}); err == nil || !strings.Contains(err.Error(), "failed to authenticate") {
			t.Fatalf("a signed read: %v", err)
		}
		read, ping := c.cap.last(t, "/read"), c.cap.last(t, "/ping")
		tip := v.tipOf("appa")
		if r := v.again(t, read, nil); r.status != 200 || signedReply(r) { // a read writes nothing: sent again, answered again
			t.Fatalf("the read again: %s", r)
		}

		// Refused, every one plain, nothing written: copies of the admitted write (the kernel's replay
		// key, WP-K12), no session of this instance (the kernel's door), malformed headers (the front).
		r := v.again(t, ping, nil) // a replayed write
		wantErr(t, r, 409, "ERR_REPLAYED")
		r = v.again(t, ping, func(h http.Header) { h.Set("Content-Type", "application/octet-stream; x=1") }) // the K10 copy
		wantErr(t, r, 409, "ERR_REPLAYED")
		r = v.again(t, ping, func(h http.Header) { h.Set("X-Bsv-Auth-Signature", otherS(t, h.Get("X-Bsv-Auth-Signature"))) }) // a high-S copy
		wantErr(t, r, 409, "ERR_REPLAYED")
		r = v.again(t, read, func(h http.Header) {
			h.Set("X-Bsv-Auth-Your-Nonce", base64.StdEncoding.EncodeToString(make([]byte, 48)))
		})
		wantErr(t, r, 401, "ERR_SESSION")
		other, _ := ec.NewPrivateKey()
		r = v.again(t, read, func(h http.Header) {
			h.Set("X-Bsv-Auth-Identity-Key", other.PubKey().ToDERHex())
			h.Set("X-Bsv-Auth-Nonce", base64.StdEncoding.EncodeToString(make([]byte, 32)))
		})
		wantErr(t, r, 401, "ERR_SESSION") // another identity
		atB := read
		atB.url = strings.Replace(read.url, "appa.localhost", "appb.localhost", 1)
		wantErr(t, v.again(t, atB, nil), 401, "ERR_SESSION") // a session made with appa, at appb
		wantErr(t, v.again(t, read, func(h http.Header) { h.Del("X-Bsv-Auth-Signature") }), 400, "ERR_AUTH_MALFORMED")
		// A fresh nonce under the old signature does not verify: the kernel's 401.
		r = v.again(t, ping, func(h http.Header) {
			n := make([]byte, 32)
			rand.Read(n)
			h.Set("X-Bsv-Auth-Nonce", base64.StdEncoding.EncodeToString(n))
		})
		wantErr(t, r, 401, "ERR_AUTH_FAILED")
		for _, r := range []reply{v.again(t, ping, nil), v.again(t, atB, nil), r} {
			if signedReply(r) {
				t.Fatalf("a refusal signed: %v", r.header)
			}
		}
		if v.tipOf("appa") != tip {
			t.Fatal("a refused request wrote")
		}

		// A new client shakes hands and is served.
		if r := v.client().fetch(t, "POST", v.at("appa", "/ping"), "application/octet-stream", []byte("new")); r.status != 200 {
			t.Fatalf("a new client: %s", r)
		}

		// A submit to the fixture app (the chain's view pass, the joined job's write): the client accepts the
		// signed answer.
		v.txstatus("ts")
		if r := v.client().fetch(t, "POST", v.at("ts", "/txstatus/submit"), "application/octet-stream", v.spend()); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}

		// The handshake by path: POST /@appa/.well-known/auth (a client that sets its own base): the
		// instance's row answers it; a message that is no initialRequest is its 400, plain.
		body, _ := json.Marshal(map[string]any{"version": "0.1", "messageType": "initialRequest", "identityKey": c.key.PubKey().ToDERHex(),
			"initialNonce": base64.StdEncoding.EncodeToString(make([]byte, 48)), "requestedCertificates": map[string]any{"certifiers": []any{}, "types": map[string]any{}}})
		r = v.post("/@appa/.well-known/auth", body)
		if r.status != 200 || !has(r.body, `"messageType":"initialResponse"`) || signedReply(r) {
			t.Fatalf("handshake by path: %s", r)
		}
		wantErr(t, v.post("/@appa/.well-known/auth", []byte(`{"messageType":"certificateRequest","version":"0.1"}`)), 400, "ERR_AUTH_UNSUPPORTED")
	})
}

// The instance a request names: `/@<handle>` first, else its host name's first label.
func TestHostNames(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		v.app("Up", true) // not a DNS label: by path only
		get := func(host, path string) reply {
			req, _ := http.NewRequest("GET", "http://"+v.h.Addr().String()+path, nil)
			req.Host = host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			bb, _ := io.ReadAll(resp.Body)
			return reply{resp.StatusCode, resp.Header, bb}
		}
		for _, h := range []string{"appa.localhost", "APPA.localhost:8080", "appa.example.com", "appa.a.b."} {
			if r := get(h, "/read"); r.status != 200 {
				t.Fatalf("%s: %s", h, r)
			}
		}
		for _, h := range []string{"appa", "127.0.0.1", "[::1]:80", "nobody.localhost", "up.localhost", "-appa.localhost", "app_a.localhost"} {
			wantErr(t, get(h, "/read"), 404, "ERR_NO_INSTANCE")
		}
		if r := get("nobody.localhost", "/@appa/read"); r.status != 200 { // the path wins
			t.Fatalf("by path: %s", r)
		}
		if r := get("127.0.0.1", "/@Up/read"); r.status != 200 {
			t.Fatalf("a handle that is not a DNS label, by path: %s", r)
		}
	})
}
