package host

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/gohost/engine/enginetest"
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
