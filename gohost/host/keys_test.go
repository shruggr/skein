package host

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/engine/enginetest"
	"github.com/shruggr/skein/gohost/keys"
)

// wire: an http.RoundTripper that keeps the headers of the last answer to a request that is not
// the handshake, as they came over the wire (go-sdk's client does not hand the BRC-104 reply
// headers on in its Fetch answer).
type wire struct {
	mu   sync.Mutex
	last http.Header
	base http.RoundTripper
}

func (w *wire) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := w.base.RoundTrip(r)
	if err == nil && !strings.HasSuffix(r.URL.Path, "/.well-known/auth") {
		w.mu.Lock()
		w.last = resp.Header.Clone()
		w.mu.Unlock()
	}
	return resp, err
}

// H1: Keys is the host's own: the instance's wallet from Keys has the identity key a signed reply of
// that instance names.
func TestKeys(t *testing.T) {
	eachBackend(t, func(t *testing.T, b enginetest.Backend) {
		v := newEnv(t, b, opt{})
		v.app("appa", true)
		k, _ := ec.NewPrivateKey()
		w, _ := wallet.NewCompletedProtoWallet(k)
		tr := &wire{base: dialer(v.h.Addr().String())}
		c := &client{key: k, af: authhttp.New(w, authhttp.WithHttpClientTransport(tr), authhttp.WithoutLogging())}
		r := c.fetch(t, "GET", v.at("appa", "/read"), "", nil)
		r.header = tr.last
		if r.status != 200 || !signedReply(r) {
			t.Fatalf("%s", r)
		}
		iw, err := v.h.Keys().Wallet("appa")
		if err != nil {
			t.Fatal(err)
		}
		pk, err := iw.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := r.header.Get("x-bsv-auth-identity-key"); got != pk.PublicKey.ToDERHex() {
			t.Fatalf("the reply's identity key %s, Keys' %s", got, pk.PublicKey.ToDERHex())
		}
	})
}

// Section 8, KEYS: one master key, each instance's key derived by a name, the host's setting. With a
// key name every instance's identity is the master's child by that name, and a second start of the
// home is the same identity; with none, each instance's is the child by its own handle.
func TestKeyName(t *testing.T) {
	ctx := context.Background()
	c := Config{Home: filepath.Join(t.TempDir(), "named"), Network: Regtest, KeyName: "exchange", Listen: "127.0.0.1:0", Runtime: enginetest.Backends()[0].New, Kernels: 2, Log: quiet}
	var mk *ec.PrivateKey
	for i := 0; i < 2; i++ {
		h, err := Start(ctx, c)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		if mk == nil {
			if mk, err = keys.ReadKeyFile(filepath.Join(c.Home, keys.MasterKeyName)); err != nil {
				t.Fatal(err)
			}
		}
		want, _ := wallet.NewKeyDeriver(mk).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, "exchange", wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
		for _, hd := range []string{"a", "b"} {
			w, _ := h.Keys().Wallet(hd)
			r, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			if err != nil || !r.PublicKey.IsEqual(want.PubKey()) {
				t.Fatalf("start %d, %s: not the name's key (%v)", i, hd, err)
			}
		}
		stop(t, h)
	}
	c.KeyName = ""
	h, err := Start(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	defer stop(t, h)
	for _, hd := range []string{"a", "b"} {
		want, _ := wallet.NewKeyDeriver(mk).DerivePrivateKey(wallet.Protocol{SecurityLevel: 2, Protocol: "skein instance"}, hd, wallet.Counterparty{Type: wallet.CounterpartyTypeSelf})
		w, _ := h.Keys().Wallet(hd)
		if r, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, ""); err != nil || !r.PublicKey.IsEqual(want.PubKey()) {
			t.Fatalf("no key name, %s: not the key by its handle (%v)", hd, err)
		}
	}
}
