package host

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/front"
	"github.com/shruggr/skein/gohost/signed"
)

// cardOf: the card answer at host (a Host header) and target, decoded; the raw answer beside it.
func (v *env) cardOf(host, target string) (front.Card, reply) {
	v.t.Helper()
	r := v.rawAt("GET", target, host, nil, nil)
	var c front.Card
	if r.status == 200 {
		if err := json.Unmarshal(r.body, &c); err != nil {
			v.t.Fatalf("GET %s at %s: %s: %v", target, host, r, err)
		}
	}
	return c, r
}

// signedTo: one POST of path (an empty dag-cbor map) from w to the instance h signed for the default
// door with counterparty (package signed), handed in through ServeRecord: its status and body.
func (v *env) signedTo(w *wallet.CompletedProtoWallet, h string, counterparty []byte, path string) reply {
	v.t.Helper()
	body := dagcbor.MustEncode(map[string]any{})
	hs := map[string]string{"content-type": "application/cbor"}
	sig, err := signed.Signature(context.Background(), w, counterparty, map[string]any{"method": http.MethodPost, "path": path, "query": "", "headers": hs, "body": body})
	if err != nil {
		v.t.Fatal(err)
	}
	rw := httptest.NewRecorder()
	v.h.Front().ServeRecord(context.Background(), rw, h, 0, front.Record{Method: http.MethodPost, Path: path, Headers: hs, Body: body, Signature: sig})
	return reply{rw.Code, rw.Header(), rw.Body.Bytes()}
}

// identityOf: the card's identity as 33 bytes.
func identityOf(t testing.TB, c front.Card) []byte {
	t.Helper()
	b, err := hex.DecodeString(c.Identity)
	if err != nil || len(b) != 33 || hex.EncodeToString(b) != c.Identity {
		t.Fatalf("identity %q: not 33 bytes of lower-case hex", c.Identity)
	}
	return b
}

// BUILD-host-3: the instance card, `GET /.well-known/skein` at an instance's origin — `/@<handle>/`, its
// host name, an exact -host-name, the default instance's address — answered by the host, unsigned, no
// request reaching the kernel (the log does not move): {handle, identity, origin} — the released host's
// card (skein v0.9.1 router.ts:2142-2151) without `claimed`: whether an instance is claimed is the claim
// route's answer (the first claim taken, a second refused; one born granted root refuses the first).
// identity is the instance's key: a request signed for the default door toward it is verified (the
// instance's wallet derives the sender's key); toward another key refused by the kernel (door.zig
// signed). The claim (`/kernel/claim`, the brc104 door) is a wallet's BRC-104 request at the
// instance's origin. origin: the released rule
// with no settings —
// http://<handle>.localhost:<port>, a handle no host name can name at http://127.0.0.1:<port>/@<handle>;
// the -host-name table not consulted. A missing or stopped instance: 404 ERR_NO_INSTANCE. A POST at the path goes to the instance as before.
func TestInstanceCard(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{dflt: "u", hostNames: map[string]string{"id.localhost": "g"}})
		ctx := context.Background()
		img := image(t, rootApp(t))
		key, _ := ec.NewPrivateKey()
		claimant, _ := wallet.NewCompletedProtoWallet(key)
		ck, err := claimant.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		if err != nil {
			t.Fatal(err)
		}
		bc := newClient(key, claimant, dialer(v.h.Addr().String()))
		for _, h := range []string{"u", "c", "a_1"} {
			if _, err := v.h.Maker().Create(ctx, h, img); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := v.h.Maker().CreateGranting(ctx, "g", img, map[string][]string{"root": {hex.EncodeToString(ck.PublicKey.Compressed())}}); err != nil {
			t.Fatal(err)
		}
		_, port, _ := net.SplitHostPort(v.h.Addr().String())
		bare := "127.0.0.1:" + port

		// Every address of u answers the same card, byte for byte; the default instance's too.
		_, own := v.cardOf(bare, "/@u/.well-known/skein")
		if own.status != 200 || own.header.Get("Content-Type") != "application/json" || own.header.Get("x-bsv-auth-signature") != "" {
			t.Fatalf("/@u/.well-known/skein: %s %v", own, own.header)
		}
		want := `{"handle":"u","identity":"` + mustIdentity(t, v.h, "u") + `","origin":"http://u.localhost:` + port + `"}`
		if string(own.body) != want {
			t.Fatalf("u's card %s, want %s", own.body, want)
		}
		for _, at := range [][2]string{{"u.localhost:" + port, "/.well-known/skein"}, {bare, "/.well-known/skein"}, {"localhost:" + port, "/.well-known/skein"}, {"nobody.localhost:" + port, "/.well-known/skein"}, {"c.localhost:" + port, "/@u/.well-known/skein"}} {
			if _, r := v.cardOf(at[0], at[1]); r.status != 200 || !bytes.Equal(r.body, own.body) {
				t.Fatalf("%s at %s: %s (u's own: %s)", at[1], at[0], r, own)
			}
		}
		// -host-name: g's card, its origin the template's (the table is not consulted); born granted root: a
		// claim is refused.
		gc, r := v.cardOf("id.localhost:"+port, "/.well-known/skein")
		if r.status != 200 || gc.Handle != "g" || gc.Origin != "http://g.localhost:"+port {
			t.Fatalf("g at id.localhost: %s", r)
		}
		if r := v.claimAt(bc, "g"); r.status == 200 {
			t.Fatalf("a claim of g, born granted root, was taken: %s", r)
		}
		// A handle no host name can name: its origin is /@<handle> on the host's own.
		if ac, r := v.cardOf(bare, "/@a_1/.well-known/skein"); r.status != 200 || ac.Origin != "http://127.0.0.1:"+port+"/@a_1" {
			t.Fatalf("a_1: %s", r)
		}

		// The claim over BRC-104: taken, and a second refused.
		cc, _ := v.cardOf(bare, "/@c/.well-known/skein")
		if r := v.claimAt(bc, "c"); r.status != 200 {
			t.Fatalf("the claim: %s", r)
		}
		if r := v.claimAt(bc, "c"); r.status == 200 {
			t.Fatalf("a second claim was taken: %s", r)
		}
		if c2, r := v.cardOf(bare, "/@c/.well-known/skein"); c2.Identity != cc.Identity {
			t.Fatalf("after the claim: %s", r)
		}
		// identity: the key a default-door signature names as its counterparty. Toward another key:
		// refused (the kernel's 401); toward the card's identity: the claimant's root request is taken
		// (the claim wrote root).
		other, _ := ec.NewPrivateKey()
		if r := v.signedTo(claimant, "c", other.PubKey().Compressed(), "/next/root"); r.status != 401 || !has(r.body, "another key") {
			t.Fatalf("a request toward another key: %s", r)
		}
		if r := v.signedTo(claimant, "c", identityOf(t, cc), "/next/root"); r.status != 200 {
			t.Fatalf("the claimant's root request: %s", r)
		}

		// Reading the card logs nothing.
		tip := v.tipOf("u")
		for i := 0; i < 3; i++ {
			v.cardOf(bare, "/.well-known/skein")
		}
		if v.tipOf("u") != tip {
			t.Fatal("reading the card moved u's log")
		}

		// Any other method at the path: the instance's, as before (the kernel's: no row there), nothing logged.
		for _, at := range []string{"/@u/.well-known/skein", "/.well-known/skein"} {
			if r := v.rawAt("POST", at, bare, nil, nil); !isErr(r, 404, "ERR_NOT_FOUND") || !has(r.body, "no row for this path") {
				t.Fatalf("POST %s: %s", at, r)
			}
		}
		if r := v.rawAt("GET", "/@u/.well-known/skein/x", bare, nil, nil); !isErr(r, 404, "ERR_NOT_FOUND") || !has(r.body, "no row for this path") {
			t.Fatalf("GET a longer path: %s", r)
		}

		// No card: a missing instance, a stopped instance (path, host name, the default instance's
		// address); started again: its card.
		if _, r := v.cardOf(bare, "/@nobody/.well-known/skein"); !isErr(r, 404, "ERR_NO_INSTANCE") {
			t.Fatalf("/@nobody: %s", r)
		}
		if err := v.h.StopInstance(ctx, "u"); err != nil {
			t.Fatal(err)
		}
		for _, at := range [][2]string{{bare, "/@u/.well-known/skein"}, {"u.localhost:" + port, "/.well-known/skein"}, {bare, "/.well-known/skein"}} {
			if _, r := v.cardOf(at[0], at[1]); !isErr(r, 404, "ERR_NO_INSTANCE") || !has(r.body, "no instance u here") {
				t.Fatalf("u stopped, %s at %s: %s", at[1], at[0], r)
			}
		}
		if err := v.h.StartInstance(ctx, "u"); err != nil {
			t.Fatal(err)
		}
		if _, r := v.cardOf(bare, "/.well-known/skein"); r.status != 200 || !bytes.Equal(r.body, own.body) {
			t.Fatalf("u started: %s", r)
		}
	})
}

// mustIdentity: the identity key handle's wallet answers as, lower-case hex.
func mustIdentity(t testing.TB, h *Host, handle string) string {
	t.Helper()
	pk, err := h.Keys().Identity(handle)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(pk)
}

// BUILD-host-3 under a shared key name: every instance's card names the name's one key, and a request
// signed toward it is what the kernel takes (after a BRC-104 claim, the root request); with no key
// name every instance has its own key (TestInstanceCard).
func TestInstanceCardSharedName(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{keyName: "exchange"})
		ctx := context.Background()
		img := image(t, rootApp(t))
		key, _ := ec.NewPrivateKey()
		claimant, _ := wallet.NewCompletedProtoWallet(key)
		bc := newClient(key, claimant, dialer(v.h.Addr().String()))
		one := mustIdentity(t, v.h, "exchange")
		for _, h := range []string{"s1", "s2"} {
			if _, err := v.h.Maker().Create(ctx, h, img); err != nil {
				t.Fatal(err)
			}
			c, r := v.cardOf(v.h.Addr().String(), "/@"+h+"/.well-known/skein")
			if r.status != 200 || c.Identity != one {
				t.Fatalf("%s: %s (the name's key %s)", h, r, one)
			}
			if r := v.claimAt(bc, h); r.status != 200 {
				t.Fatalf("%s: the claim: %s", h, r)
			}
			if r := v.claimAt(bc, h); r.status == 200 {
				t.Fatalf("%s: a second claim was taken: %s", h, r)
			}
			if r := v.signedTo(claimant, h, identityOf(t, c), "/next/root"); r.status != 200 {
				t.Fatalf("%s: a root request toward the card's identity: %s", h, r)
			}
		}
		// no key name: two instances, two keys
		w := newEnv(t, b, opt{})
		for _, h := range []string{"p1", "p2"} {
			if _, err := w.h.Maker().Create(ctx, h, img); err != nil {
				t.Fatal(err)
			}
		}
		c1, _ := w.cardOf(w.h.Addr().String(), "/@p1/.well-known/skein")
		c2, _ := w.cardOf(w.h.Addr().String(), "/@p2/.well-known/skein")
		if c1.Identity == "" || c1.Identity == c2.Identity || c1.Identity != mustIdentity(t, w.h, "p1") {
			t.Fatalf("no key name: %q %q", c1.Identity, c2.Identity)
		}
	})
}

// BUILD-host-3: OriginOf, the released rule (router.ts:653, :685-689) with its two settings.
func TestOriginOf(t *testing.T) {
	port := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 8100}
	for _, c := range []struct {
		origin, instance string
		addr             net.Addr
		handle, want     string
	}{
		{"", "", port, "swap", "http://swap.localhost:8100"},
		{"", "", port, "ab12_0", "http://127.0.0.1:8100/@ab12_0"},
		{"", "", nil, "swap", "http://swap.localhost:0"},
		{"https://testnet.openex.dev", "https://testnet.openex.dev", port, "swap", "https://testnet.openex.dev"},
		{"https://testnet.openex.dev/", "https://testnet.openex.dev", port, "ab12_0", "https://testnet.openex.dev/@ab12_0"},
		{"https://swap.skein.nexus", "https://{handle}.skein.nexus", port, "discovery", "https://discovery.skein.nexus"},
		{"http://h:{port}//", "", port, "Weird/x", "http://h:8100/@Weird%2Fx"},
	} {
		h := &Host{c: Config{Origin: c.origin, InstanceOrigin: c.instance}, addr: c.addr}
		if got := h.OriginOf(c.handle); got != c.want {
			t.Errorf("%q %q %v %s: %q, want %q", c.origin, c.instance, c.addr, c.handle, got, c.want)
		}
	}
}

// rootApp: an app folder of the test app `next` (kernel-zig/test/call/next.wasm) with a root row
// (/next/root) and a read row.
func rootApp(t testing.TB) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "next")
	for _, sub := range []string{"etc", "bin"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	wasm, err := os.ReadFile(filepath.Join(root, "kernel-zig", "test", "call", "next.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "next.wasm"), wasm, 0o644); err != nil {
		t.Fatal(err)
	}
	man := map[string]any{"kind": "app", "name": "next", "version": "0.1.0", "programs": map[string]any{"main": "bin/next.wasm"},
		"routes": []any{
			map[string]any{"kind": "read", "path": "/next/read", "role": "anyone", "handler": "next.main.read"},
			map[string]any{"kind": "request", "path": "/next/root", "role": "root", "handler": "next.main.handle"},
		}}
	b, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "etc", "app.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}
