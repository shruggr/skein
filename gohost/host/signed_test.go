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

	"github.com/shruggr/skein/gohost/auth"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/pool"
)

// sent: one request as the client sent it, to send again (a replay) or altered.
type sent struct {
	method, url string
	header      http.Header
	body        []byte
}

// capture: an http.RoundTripper that dials the host whatever the URL's host name (so
// `<handle>.localhost` needs no resolver) and keeps every request it carried.
type capture struct {
	mu   sync.Mutex
	got  []sent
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
	return c.base.RoundTrip(r)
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

// client: go-sdk's own BRC-104 client (authhttp.AuthFetch) with a fresh key.
type client struct {
	key *ec.PrivateKey
	af  *authhttp.AuthFetch
	cap *capture
}

func (v *env) client() *client {
	k, _ := ec.NewPrivateKey()
	w, _ := wallet.NewCompletedProtoWallet(k)
	c := &capture{base: dialer(v.h.Addr().String())}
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
	resp, err := c.af.Fetch(context.Background(), url, o)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return reply{resp.StatusCode, resp.Header, b}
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

// tipAdmitted: h's newest admitting step's kernel part and the door it links (kernel-app stage 4:
// COMMIT's step, `kernel.commit`, links the door it admitted by, a block of its own).
func (v *env) tipAdmitted(h string) (k, d map[string]any) {
	v.t.Helper()
	if err := v.h.Pool().View(context.Background(), h, func(c *pool.Call) error {
		rows := okv(v.t)(c.Op("events", map[string]any{"name": "kernel/step"})).([]any)
		for i := len(rows) - 1; i >= 0; i-- {
			st := rows[i].(map[string]any)["record"].(map[string]any)
			kp := okv(v.t)(c.Op("get", st["kernel"].(cid.Cid))).(map[string]any)
			dc, ok := kp["door"].(cid.Cid)
			if kp["method"] != "kernel.commit" || !ok {
				continue
			}
			k, d = kp, okv(v.t)(c.Op("get", dc)).(map[string]any)
			return nil
		}
		return nil
	}); err != nil {
		v.t.Fatal(err)
	}
	return k, d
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

// THE GATE AND THE SIGNED REPLY, with go-sdk's own client at an instance's own host name.
func TestSigned(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		v.app("appb", true)
		c := v.client()

		// A signed read and a signed READY commit: the client accepted both signed replies.
		if r := c.fetch(t, "GET", v.at("appa", "/read"), "", nil); r.status != 200 {
			t.Fatalf("read: %s", r)
		}
		if hs := c.cap.last(t, "/.well-known/auth"); !strings.HasPrefix(hs.url, "http://appa.localhost:") {
			t.Fatalf("the handshake went to %s", hs.url)
		}
		if r := c.fetch(t, "POST", v.at("appa", "/ping"), "application/octet-stream", []byte("hi")); r.status != 200 || !has(r.body, "/ping") {
			t.Fatalf("ping: %s", r)
		}
		e, d := v.tipAdmitted("appa")
		if d["scheme"] != "brc104" || !bytes.Equal(d["principal"].([]byte), c.key.PubKey().Compressed()) || d["unique"] == nil {
			t.Fatalf("door %v", d)
		}
		// The record's signature is the module's map; its path the path as sent, base 0.
		var rec map[string]any
		if err := v.h.Pool().View(context.Background(), "appa", func(c *pool.Call) error {
			rec = okv(t)(c.Op("get", e["request"].(cid.Cid))).(map[string]any)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if p := rec["payload"].(map[string]any)["path"]; p != "/ping" || rec["signature"].(map[string]any)["scheme"] != "brc104" || d["base"] != nil {
			t.Fatalf("record %v", rec)
		}
		read, ping := c.cap.last(t, "/read"), c.cap.last(t, "/ping")
		tip := v.tipOf("appa")

		// Refused by the HOST before the kernel, unsigned.
		r := v.again(t, read, nil) // a replayed read
		wantErr(t, r, 409, "ERR_REPLAYED")
		r = v.again(t, ping, nil) // a replayed write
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
		for _, r := range []reply{v.again(t, read, nil), v.again(t, atB, nil)} {
			if signedReply(r) {
				t.Fatalf("a host refusal signed: %v", r.header)
			}
		}
		if v.tipOf("appa") != tip {
			t.Fatal("a refused request wrote")
		}

		// After the gate, the KERNEL: a fresh nonce under the old signature does not verify — its 401,
		// signed.
		r = v.again(t, ping, func(h http.Header) {
			n := make([]byte, 32)
			rand.Read(n)
			h.Set("X-Bsv-Auth-Nonce", base64.StdEncoding.EncodeToString(n))
		})
		wantErr(t, r, 401, "ERR_AUTH_FAILED")
		if !signedReply(r) {
			t.Fatalf("the kernel's refusal is not signed: %v", r.header)
		}

		// WP-K12, by the kernel: the host's sessions cleared and the same session kept again (so the
		// gate's used nonces are gone): the content-type copy and the high-S copy of the admitted
		// write are the kernel's 409, signed.
		var sess auth.Session
		hsk := c.cap.last(t, "/.well-known/auth")
		var req struct{ InitialNonce string }
		json.Unmarshal(hsk.body, &req)
		sess.Peer, sess.PeerNonce = c.key.PubKey().Compressed(), req.InitialNonce
		sess.Nonce = ping.header.Get("X-Bsv-Auth-Your-Nonce")
		for _, alter := range []func(h http.Header){
			func(h http.Header) { h.Set("Content-Type", "application/octet-stream; x=1") },
			func(h http.Header) { h.Set("X-Bsv-Auth-Signature", otherS(t, h.Get("X-Bsv-Auth-Signature"))) },
		} {
			v.h.Sessions().Clear()
			if err := v.h.Sessions().Add("appa", sess); err != nil {
				t.Fatal(err)
			}
			r = v.again(t, ping, alter)
			wantErr(t, r, 409, "ERR_REPLAYED")
			if !signedReply(r) {
				t.Fatalf("the kernel's 409 is not signed: %v", r.header)
			}
		}
		if v.tipOf("appa") != tip {
			t.Fatal("a copy wrote")
		}

		// go-sdk's client on a session the host forgot (v1.7.10, "[Auth] Re-handshake once when the server
		// drops the session (#449)"): the host's unsigned 401 ERR_SESSION is its ErrServerLostSession
		// (G/auth/transports/simplified_http_transport.go generalResponseIndicatesLostSession: status
		// 401); it drops that session, shakes hands again ONCE and sends the request again: 200.
		count := func(path string) int {
			c.cap.mu.Lock()
			defer c.cap.mu.Unlock()
			n := 0
			for _, x := range c.cap.got {
				if strings.HasSuffix(strings.SplitN(x.url, "?", 2)[0], path) {
					n++
				}
			}
			return n
		}
		hs0, rd0 := count("/.well-known/auth"), count("/read")
		v.h.Sessions().Clear()
		if r := c.fetch(t, "GET", v.at("appa", "/read"), "", nil); r.status != 200 {
			t.Fatalf("go-sdk's client on a forgotten session: %s", r)
		}
		if hs, rd := count("/.well-known/auth")-hs0, count("/read")-rd0; hs != 1 || rd != 2 {
			t.Fatalf("go-sdk's client on a forgotten session: %d handshakes, %d sends of the read (want 1, 2)", hs, rd)
		}
		// A new client shakes hands and is served.
		if r := v.client().fetch(t, "GET", v.at("appa", "/read"), "", nil); r.status != 200 {
			t.Fatalf("a new client: %s", r)
		}

		// A submit to the fixture app (the chain's CHECK, the joined COMMIT): the client accepts the
		// signed answer.
		v.txstatus("ts")
		if r := v.client().fetch(t, "POST", v.at("ts", "/txstatus/submit"), "application/octet-stream", v.spend()); r.status != 200 {
			t.Fatalf("submit: %s", r)
		}

		// The handshake by path: POST /@appa/.well-known/auth (a client that sets its own base).
		body, _ := json.Marshal(map[string]any{"version": "0.1", "messageType": "initialRequest", "identityKey": c.key.PubKey().ToDERHex(),
			"initialNonce": base64.StdEncoding.EncodeToString(make([]byte, 48)), "requestedCertificates": map[string]any{"certifiers": []any{}, "types": map[string]any{}}})
		r = v.post("/@appa/.well-known/auth", body)
		if r.status != 200 || !has(r.body, `"messageType":"initialResponse"`) {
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
