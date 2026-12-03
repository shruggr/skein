package host

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/engine/enginetest"
)

// H2: two host names reach one instance — `id.localhost` by the host-name table, `app.localhost` by
// its first label — on the front (unsigned and signed) and through Front().InstanceOf; a table that
// names nothing, or names one host twice, is refused at start with nothing written.
func TestHostNameTable(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{noNode: true, hostNames: map[string]string{"id.localhost": "app"}})
		v.app("app", true)
		byTable := v.rawAt("GET", "/read", "id.localhost", nil, nil)
		byLabel := v.rawAt("GET", "/read", "app.localhost", nil, nil)
		if byTable.status != 200 || !bytes.Equal(byTable.body, byLabel.body) || byLabel.status != 200 {
			t.Fatalf("id: %s; app: %s", byTable, byLabel)
		}
		if r := v.rawAt("GET", "/read", "id2.localhost", nil, nil); r.status != 404 {
			t.Fatalf("a name in no table: %s", r)
		}
		for _, host := range []string{"id.localhost:1", "ID.localhost.", "app.localhost"} {
			if h, base, ok := v.h.Front().InstanceOf(host, "/x"); !ok || h != "app" || base != 0 {
				t.Fatalf("InstanceOf(%q): %q %d %v", host, h, base, ok)
			}
		}
		// Signed, at each name: go-sdk's authhttp shakes hands at that origin; both commits are app's.
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		c := &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(dialer(v.h.Addr().String())), authhttp.WithoutLogging())}
		before := len(v.logged("app"))
		for _, host := range []string{"id", "app"} {
			if r := c.fetch(t, "POST", v.at(host, "/ping"), "application/octet-stream", []byte(host)); r.status != 200 {
				t.Fatalf("signed at %s: %s", host, r)
			}
			d := v.tipEntry("app")["door"].(map[string]any)
			if d["scheme"] != "brc104" || !bytes.Equal(d["principal"].([]byte), k.PubKey().Compressed()) {
				t.Fatalf("at %s: door %v", host, d)
			}
		}
		if n := len(v.logged("app")) - before; n != 2 {
			t.Fatalf("app logged %d requests, want 2", n)
		}
	})
	for _, names := range []map[string]string{{"": "app"}, {"id.localhost": ""}, {"Id.Localhost": "a", "id.localhost.:8080": "b"}} {
		home := filepath.Join(t.TempDir(), "home")
		if h, err := Start(context.Background(), Config{Home: home, HostNames: names, Log: quiet}); err == nil {
			h.Stop(context.Background())
			t.Fatalf("%v: started", names)
		}
		if _, err := os.Stat(home); !os.IsNotExist(err) {
			t.Fatalf("%v: the home was touched (%v)", names, err)
		}
	}
}

// wireAll: an http.RoundTripper that adds an Origin header to every request (a page at another
// origin) and keeps every answer's headers by path, as they came over the wire.
type wireAll struct {
	mu     sync.Mutex
	origin string
	got    map[string]http.Header
	base   http.RoundTripper
}

func (w *wireAll) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Origin", w.origin)
	resp, err := w.base.RoundTrip(r)
	if err == nil {
		w.mu.Lock()
		w.got[r.URL.Path] = resp.Header.Clone()
		w.mu.Unlock()
	}
	return resp, err
}

// corsReadable: by the Fetch standard's CORS rules for a request without credentials (AuthFetch
// sends none), whether script at another origin may read the answer and each header named: the
// origin allowed (`*`), and each header CORS-safelisted or exposed (`*` exposes all).
func corsReadable(t testing.TB, h http.Header, names ...string) {
	t.Helper()
	if h.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("no Access-Control-Allow-Origin: %v", h)
	}
	safelisted := map[string]bool{"cache-control": true, "content-language": true, "content-length": true, "content-type": true, "expires": true, "last-modified": true, "pragma": true}
	exposed := map[string]bool{}
	for _, x := range strings.Split(h.Get("Access-Control-Expose-Headers"), ",") {
		exposed[strings.ToLower(strings.TrimSpace(x))] = true
	}
	for _, n := range names {
		if h.Get(n) == "" {
			t.Fatalf("%s: not in the answer (%v)", n, h)
		}
		if !safelisted[n] && !exposed["*"] && !exposed[n] {
			t.Fatalf("%s: not exposed (%v)", n, h)
		}
	}
}

// H2: CORS on the host. A preflight (at the table's name, to the handshake and to an app route) gets
// 204 and the headers, and reaches nothing: the log is unchanged and no session is made. A
// cross-origin signed request (go-sdk's authhttp, an Origin header on every request): the
// handshake's answer and the signed answer are readable by script at that origin, every header the
// stock AuthFetch reads exposed (SDK SimplifiedFetchTransport.js:155-166, 208, 250-256); an unsigned
// read and a 404 carry the headers too.
func TestCORSHost(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{noNode: true, hostNames: map[string]string{"id.localhost": "app"}})
		v.app("app", true)
		tip := v.tipOf("app")
		pre := map[string]string{"Origin": "https://accounts.localhost", "Access-Control-Request-Method": "POST",
			"Access-Control-Request-Headers": "content-type,x-bsv-auth-version,x-bsv-auth-identity-key,x-bsv-auth-nonce,x-bsv-auth-your-nonce,x-bsv-auth-signature,x-bsv-auth-request-id"}
		for _, c := range []struct{ target, host string }{{"/.well-known/auth", "id.localhost"}, {"/ping", "id.localhost"}, {"/@app/ping", "example.com"}} {
			r := v.rawAt("OPTIONS", c.target, c.host, pre, nil)
			if r.status != 204 || len(r.body) != 0 {
				t.Fatalf("preflight %s: %s", c.target, r)
			}
			for _, h := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Access-Control-Expose-Headers"} {
				if r.header.Get(h) != "*" {
					t.Fatalf("preflight %s: %s %q", c.target, h, r.header.Get(h))
				}
			}
		}
		if v.tipOf("app") != tip || v.h.Sessions().Len() != 0 {
			t.Fatal("a preflight reached the kernel or the session gate")
		}
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		tr := &wireAll{origin: "https://accounts.localhost", got: map[string]http.Header{}, base: dialer(v.h.Addr().String())}
		c := &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(tr), authhttp.WithoutLogging())}
		if r := c.fetch(t, "POST", v.at("id", "/ping"), "application/json", []byte(`{"a":1}`)); r.status != 200 {
			t.Fatalf("cross-origin signed: %s", r)
		}
		tr.mu.Lock()
		hs, ping := tr.got["/.well-known/auth"], tr.got["/ping"]
		tr.mu.Unlock()
		corsReadable(t, hs, "content-type")
		corsReadable(t, ping, "x-bsv-auth-version", "x-bsv-auth-identity-key", "x-bsv-auth-signature", "x-bsv-auth-nonce",
			"x-bsv-auth-your-nonce", "x-bsv-auth-request-id")
		for k := range ping {
			if lk := strings.ToLower(k); strings.HasPrefix(lk, "x-bsv-") {
				corsReadable(t, ping, lk)
			}
		}
		for _, r := range []reply{v.rawAt("GET", "/read", "id.localhost", map[string]string{"Origin": "https://x"}, nil),
			v.rawAt("GET", "/@nobody/read", "example.com", nil, nil)} {
			corsReadable(t, r.header)
		}
	})
}
