package front

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"

	"github.com/shruggr/skein/host-go/door"
	"github.com/shruggr/skein/host-go/hostdb"
	"github.com/shruggr/skein/host-go/keys"
	"github.com/shruggr/skein/host-go/machine"
)

// go-sdk's own BRC-104 client (auth/clients/authhttp, v1.7.9) against the Go front: the handshake and signed
// requests work; after the host forgets the session (a restart: sessions are memory only) the host answers
// the plain 401 Node answers, on which @bsv/sdk's AuthFetch shakes hands again (TestFlow) — go-sdk's does not:
// its Fetch fails. A reproduction for David (plan Q1); the host is not changed for it.
func TestGoSDKClient(t *testing.T) {
	key := func(label string) *ec.PrivateKey {
		d := sha256.Sum256([]byte("gh6 test key: " + label))
		k, _ := ec.PrivateKeyFromHex(hex.EncodeToString(d[:]))
		return k
	}
	signer := keys.Master(key("master"))
	id := signer.Identity("a")
	h := &fakeHost{rows: []hostdb.Row{{Handle: "a", Status: "enabled", Identity: &id}}, root: "a", signer: signer, stopping: make(chan struct{})}
	h.carryFn = func(handle string, a machine.Arrival) (door.Outcome, error) {
		return door.Outcome{Kind: "read", Answer: &machine.Answer{Status: 200, Type: "text/plain", Body: []byte("hello " + a.Request["payload"].(map[string]any)["path"].(string))}}, nil
	}
	f := New(h, Options{Rand: newStream("gh6 go client")})
	srv := httptest.NewServer(f.Handler(nil))
	defer srv.Close()
	h.origin = srv.URL

	client := authhttp.New(sdkwallet.NewTestWallet(t, key("client")))
	ctx := context.Background()
	get := func(path string) (int, string, error) {
		r, err := client.Fetch(ctx, srv.URL+path, &authhttp.SimplifiedFetchRequestOptions{Method: "POST", Headers: map[string]string{"content-type": "text/plain"}, Body: []byte("x")})
		if err != nil {
			return 0, "", err
		}
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b), nil
	}
	for i, p := range []string{"/one", "/two"} {
		status, body, err := get(p)
		if err != nil || status != 200 || body != "hello "+p {
			t.Fatalf("request %d: %d %q %v", i, status, body, err)
		}
	}
	if f.Sessions().Size("a") != 1 {
		t.Fatalf("sessions %d", f.Sessions().Size("a"))
	}
	f.Sessions().Forget("a")
	status, body, err := get("/three")
	t.Logf("go-sdk AuthFetch after the host forgot its session: status %d, body %q, error %v", status, body, err)
	// The plain 401 is the Node host's own (byte-equal: TestFlow, "AuthFetch after the host forgot the session").
	if err == nil || !strings.Contains(err.Error(), "missing version header in response") {
		t.Errorf("go-sdk's AuthFetch after a forgotten session: %d %q %v (recorded: it fails with \"missing version header in response\")", status, body, err)
	}
	if f.Sessions().Size("a") != 0 {
		t.Logf("go-sdk made %d new sessions", f.Sessions().Size("a"))
	}
}
