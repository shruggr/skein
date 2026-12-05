package host

import (
	"bytes"
	"context"
	"errors"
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
		v := newEnv(t, b, opt{noNode: true})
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

// H1: the shared-key host mode's start. A key file is read and never made (missing: refused, nothing
// made); a home holding a master key is refused with one (ErrKeyModes), its files untouched; a new
// home started with one makes no master key, its instances' identity is the key, and a second start
// with the same file is the same home.
func TestSharedKeyStart(t *testing.T) {
	ctx := context.Background()
	k, _ := ec.NewPrivateKey()
	file := filepath.Join(t.TempDir(), "one.key")
	cfg := Config{Listen: "127.0.0.1:0", Runtime: enginetest.Backends()[0].New, Kernels: 2, Log: quiet}

	// missing: refused, the home not made
	c := cfg
	c.Home, c.KeyFile = filepath.Join(t.TempDir(), "missing"), file
	if h, err := Start(ctx, c); err == nil {
		stop(t, h)
		t.Fatal("a missing key file: started")
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the key file was made")
	}
	if err := os.WriteFile(file, []byte(k.Hex()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// a home with a master key: refused, nothing made beside it
	mastered := filepath.Join(t.TempDir(), "mastered")
	c.Home, c.KeyFile = mastered, ""
	h, err := Start(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	stop(t, h)
	before, _ := os.ReadFile(filepath.Join(mastered, keys.MasterKeyName))
	c.KeyFile = file
	if h, err := Start(ctx, c); !errors.Is(err, ErrKeyModes) {
		if err == nil {
			stop(t, h)
		}
		t.Fatalf("a key file on a home with a master key: %v", err)
	} else if strings.Contains(err.Error(), k.Hex()) {
		t.Fatal("the refusal names the key")
	}
	if after, _ := os.ReadFile(filepath.Join(mastered, keys.MasterKeyName)); !bytes.Equal(before, after) {
		t.Fatal("the master key was touched")
	}

	// a new home: no master key; the identity is the key; a second start is the same home
	c.Home = filepath.Join(t.TempDir(), "shared")
	for i := 0; i < 2; i++ {
		h, err := Start(ctx, c)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		if _, err := os.Stat(filepath.Join(c.Home, keys.MasterKeyName)); err == nil {
			t.Fatal("a master key was made")
		}
		for _, hd := range []string{"a", "b"} {
			w, _ := h.Keys().Wallet(hd)
			r, err := w.GetPublicKey(ctx, wallet.GetPublicKeyArgs{IdentityKey: true}, "")
			if err != nil || !r.PublicKey.IsEqual(k.PubKey()) {
				t.Fatalf("%s: not the shared key (%v)", hd, err)
			}
		}
		st, _ := keys.ProviderKey(k, StatusKeyID)
		if !h.StatusKey().PubKey().IsEqual(st.PubKey()) {
			t.Fatal("the status key is not the shared key's child")
		}
		stop(t, h)
	}
}
