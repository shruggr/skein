package front

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shruggr/skein/gohost/dagcbor"
	"github.com/shruggr/skein/gohost/store"
	"github.com/shruggr/skein/gohost/store/mem"
)

// BUILD-host-3: the instance card is the front's own answer to a GET whose route is CardPath, at the
// instance the request names by the same rules as any request (`/@<handle>`, the host-name table, the
// first label, the default instance); missing or stopped: the 404 of any request to it, Card not asked;
// ErrNoCard: 404 as no instance; Card's other errors: the front's failure answers. The JSON keys in the
// released order. Not the card (Card not asked): another method, a longer or shorter route, no Card.
func TestCard(t *testing.T) {
	st := mem.New("chain")
	for _, h := range []string{"a", "b", "chain", "dflt", "gone"} {
		if err := st.PutRecords(store.KV{Key: store.InstanceKey(h), Value: dagcbor.MustEncode(map[string]any{})}); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	card := func(_ context.Context, h string) (Card, error) {
		asked = append(asked, h)
		switch h {
		case "chain":
			return Card{}, ErrNoCard
		case "gone":
			return Card{}, errors.New("a store failure")
		}
		return Card{Handle: h, Identity: "02ab", Origin: "http://" + h + ".localhost:1", Claimed: h == "b"}, nil
	}
	f := New(Options{Store: st, Log: quietLog(), Card: card, HostNames: map[string]string{"id.example": "b"}, Default: "dflt"})
	do := func(f *Front, method, host, target string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		r.Host = host
		w := httptest.NewRecorder()
		f.ServeHTTP(w, r)
		return w
	}
	for _, c := range []struct {
		host, target, handle string
	}{
		{"127.0.0.1:1", "/@a/.well-known/skein", "a"},
		{"a.localhost:1", "/.well-known/skein", "a"},
		{"id.example", "/.well-known/skein", "b"},
		{"id.example", "/@a/.well-known/skein?x=1", "a"},
		{"127.0.0.1:1", "/.well-known/skein", "dflt"},
		{"nobody.localhost", "/.well-known/skein", "dflt"},
	} {
		asked = nil
		w := do(f, "GET", c.host, c.target)
		want := `{"handle":"` + c.handle + `","identity":"02ab","origin":"http://` + c.handle + `.localhost:1","claimed":` + map[bool]string{true: "true", false: "false"}[c.handle == "b"] + `}`
		if w.Code != 200 || w.Body.String() != want || w.Header().Get("Content-Type") != "application/json" || w.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Errorf("%s %s: %d %s %v", c.host, c.target, w.Code, w.Body, w.Header())
		}
		if len(asked) != 1 || asked[0] != c.handle {
			t.Errorf("%s %s: Card asked for %v", c.host, c.target, asked)
		}
	}
	// No card: missing, stopped (Card never asked), the node (ErrNoCard), a failure.
	stopped := New(Options{Store: st, Log: quietLog(), Card: card, Stopped: func(h string) bool { return h == "a" }})
	for _, c := range []struct {
		f      *Front
		target string
		status int
		text   string
		asks   int
	}{
		{f, "/@nobody/.well-known/skein", 404, `"code":"ERR_NO_INSTANCE","description":"no instance nobody here"`, 0},
		{stopped, "/@a/.well-known/skein", 404, `"code":"ERR_NO_INSTANCE","description":"no instance a here"`, 0},
		{f, "/@chain/.well-known/skein", 404, `"code":"ERR_NO_INSTANCE","description":"no instance chain here"`, 1},
		{f, "/@gone/.well-known/skein", 500, `"code":"ERR_HOST","description":"the instance card failed"`, 1},
	} {
		asked = nil
		w := do(c.f, "GET", "127.0.0.1:1", c.target)
		if w.Code != c.status || !strings.Contains(w.Body.String(), c.text) || len(asked) != c.asks {
			t.Errorf("%s: %d %s (Card asked %v)", c.target, w.Code, w.Body, asked)
		}
	}
	// Not the card: Card never asked (these go on toward the kernel; this front has no pool, so they
	// are stopped right after with a panic's 500 — what matters here is that the card did not answer).
	for _, c := range []struct{ method, target string }{
		{"POST", "/@a/.well-known/skein"},
		{"PUT", "/@a/.well-known/skein"},
		{"HEAD", "/@a/.well-known/skein"},
		{"GET", "/@a/.well-known/skein/"},
		{"GET", "/@a/.well-known/skeins"},
		{"GET", "/@a/x/.well-known/skein"},
		{"GET", "/@a/.well-known/skein-host"},
	} {
		asked = nil
		w := do(f, c.method, "127.0.0.1:1", c.target)
		if len(asked) != 0 || strings.Contains(w.Body.String(), `"identity"`) {
			t.Errorf("%s %s: answered as the card: %d %s", c.method, c.target, w.Code, w.Body)
		}
	}
	// No Card: the path is the instance's as any other.
	asked = nil
	plain := New(Options{Store: st, Log: quietLog()})
	if w := do(plain, "GET", "127.0.0.1:1", "/@a/.well-known/skein"); len(asked) != 0 || strings.Contains(w.Body.String(), `"identity"`) {
		t.Errorf("no Card: %d %s", w.Code, w.Body)
	}
}
